#include "vfs_device.hpp"
#include "ws_inbox.hpp"

#include "esp_random.h"
#include "esp_timer.h"
#include "esp_websocket_client.h"
#ifdef VFS_ASYNC_TX
#include "ws_writer.hpp"
#endif
#include <atomic>
#include <cstdio>
#include <cstring>
#include <new>
#include <strings.h>

namespace vfs {
namespace {
uint32_t clockMs() { return uint32_t(esp_timer_get_time()/1000); }
bool visible(const char* s,size_t limit) {
    if (!s || !*s || std::strlen(s)>limit) return false;
    for (;*s;++s) if (*s<'!' || *s>'~') return false;
    return true;
}
bool valid(const Endpoint& e) {
    if (!visible(e.uri,256) || std::strncmp(e.uri,"wss://",6) || std::strpbrk(e.uri,"@?#\\") ||
        !visible(e.device_id,80) || !visible(e.token,512) || !e.trust_pem || !*e.trust_pem) return false;
    auto* path=std::strchr(e.uri+6,'/');
    return path && path>e.uri+6 && std::strcmp(path,"/vfs")==0;
}
} // namespace

struct Device::Runtime {
    WsInbox inbox;
#ifdef VFS_ASYNC_TX
    WsWriter writer;
#endif
    std::atomic<bool> failed{false}, opened{false};
    bool negotiated=false;
    esp_websocket_client_handle_t ws=nullptr;
    Session session;
    Endpoint endpoint;
    Audio& board;
    char conversation[32]{};
    uint32_t retry=0;

    Runtime(const Endpoint& e,Audio& a,Captions* captions): session(captions),endpoint(e),board(a) {
        std::snprintf(conversation,sizeof conversation,"call-%08lx%08lx",
                      (unsigned long)esp_random(),(unsigned long)esp_random());
    }

    static void event(void* ctx,esp_event_base_t,int32_t id,void* payload) {
        auto& self=*static_cast<Runtime*>(ctx);
        auto* d=static_cast<esp_websocket_event_data_t*>(payload);
        switch (id) {
        case WEBSOCKET_EVENT_HEADER_RECEIVED: {
            static constexpr char name[]="Sec-WebSocket-Protocol:";
            int n=sizeof(name)-1;
            if (d->data_len>=n && !strncasecmp(d->data_ptr,name,n)) {
                while (n<d->data_len && (d->data_ptr[n]==' ' || d->data_ptr[n]=='\t')) ++n;
                if (self.negotiated || d->data_len-n!=6 || std::memcmp(d->data_ptr+n,"vfs.v1",6))
                    self.failed=true;
                else self.negotiated=true;
            }
            break;
        }
        case WEBSOCKET_EVENT_CONNECTED:
            if (self.negotiated) self.opened=true;
            else self.failed=true;
            break;
        case WEBSOCKET_EVENT_DATA: {
            const WsInbox::Chunk chunk{d->op_code,d->fin,d->payload_len,
                                       d->payload_offset,d->data_ptr,d->data_len};
            if (!self.failed && !self.inbox.receive(chunk)) self.failed=true;
            break;
        }
        case WEBSOCKET_EVENT_CLOSED:
        case WEBSOCKET_EVENT_DISCONNECTED:
        case WEBSOCKET_EVENT_ERROR:
            self.failed=true;
            break;
        default: break;
        }
    }

    bool connect() {
        char headers[656];
        std::snprintf(headers,sizeof headers,"Authorization: Bearer %s\r\nDevice-Id: %s\r\n",
                      endpoint.token,endpoint.device_id);
        esp_websocket_client_config_t cfg{};
        cfg.uri=endpoint.uri;
        cfg.headers=headers;
        cfg.subprotocol="vfs.v1";
        cfg.cert_pem=endpoint.trust_pem;
        cfg.skip_cert_common_name_check=false;
        cfg.disable_auto_reconnect=true;
        cfg.buffer_size=1536;
        cfg.task_stack=8192;
#ifdef VFS_ASYNC_TX
        cfg.task_core_id_set=true;
        cfg.task_core_id=0;
#endif
        cfg.network_timeout_ms=3000;
        ws=esp_websocket_client_init(&cfg);
        if (!ws) return false;
#ifdef VFS_ASYNC_TX
        if (!writer.start(ws)) return false;
#endif
        return esp_websocket_register_events(ws,WEBSOCKET_EVENT_ANY,event,this)==ESP_OK &&
               esp_websocket_client_start(ws)==ESP_OK;
    }

    void disconnect() {
        board.shutdown();
#ifdef VFS_ASYNC_TX
        writer.stop();
#endif
        if (ws) {
            // Stop/join before resetting the callback mailbox or opening a new transport.
            esp_websocket_client_destroy(ws);
            ws=nullptr;
        }
        inbox.reset();
        failed=opened=negotiated=false;
    }

    bool send(unsigned limit=2) {
        Packet packet;
        while (limit-- && session.next(packet)) {
            auto* data=reinterpret_cast<const char*>(packet.bytes);
            int n=packet.binary ? esp_websocket_client_send_bin(ws,data,packet.size,pdMS_TO_TICKS(15))
                               : esp_websocket_client_send_text(ws,data,packet.size,pdMS_TO_TICKS(15));
            if (n!=packet.size) return false;
            if (packet.binary) break;
        }
        return true;
    }

    bool poll() {
        auto ms=clockMs();
        if (failed) session.lost(ms);
        if (opened.exchange(false) && !failed)
            session.connected("vfs.v1",conversation,ms);
        if (!failed && session.state()!=State::Offline) {
            for (unsigned n=0;n<WsInbox::capacity;++n) {
                const auto* msg=inbox.front();
                if (!msg) break;
                if (msg->opcode==1) session.text(msg->body,ms);
                else session.audio(reinterpret_cast<const uint8_t*>(msg->body),msg->size,ms);
                inbox.pop();
            }
        }
        session.tick(ms);
        if (session.state()==State::Closed) { disconnect(); return false; }
        if (session.state()==State::Offline) {
            if (failed || (ws && adopted)) {
                disconnect();
                retry=ms+500;
                adopted=false;
            }
            if (!ws && int32_t(ms-retry)>=0 && !connect()) {
                disconnect();
                retry=ms+1000;
            }
            return true;
        }
        if (session.state()==State::Idle) return true;
        adopted=true;
        if (!board.service(session,ms)) { hangup(); return false; }
#ifdef VFS_ASYNC_TX
        if (!writer.pump(session)) {
#else
        if (!send()) {
#endif
            session.lost(clockMs());
            disconnect();
            adopted=false;
            retry=clockMs()+500;
        }
        return session.state()!=State::Closed;
    }
    bool adopted=false;

    void hangup() {
        session.hangup(clockMs());
        board.shutdown();
#ifdef VFS_ASYNC_TX
        writer.stop();
#endif
        if (ws && esp_websocket_client_is_connected(ws)) send();
        disconnect();
    }
};

bool Device::begin(const Endpoint& e,Audio& a,Captions* captions) {
    if (runtime_ || !valid(e)) return false;
    lastWrites_={};
    runtime_=new (std::nothrow) Runtime(e,a,captions);
    if (runtime_ && runtime_->connect()) return true;
    hangup();
    return false;
}
bool Device::poll() { return runtime_ && runtime_->poll(); }
void Device::mute(bool value) {
    if (runtime_) {
        runtime_->session.mute(value,clockMs());
        if (!runtime_->board.service(runtime_->session,clockMs())) hangup();
    }
}
void Device::cancel() {
    if (runtime_) {
        runtime_->session.cancel(clockMs());
        if (!runtime_->board.service(runtime_->session,clockMs())) hangup();
    }
}
State Device::state() const { return runtime_ ? runtime_->session.state() : State::Closed; }
bool Device::muted() const { return runtime_ && runtime_->session.muted(); }
bool Device::playing() const { return runtime_ && runtime_->session.playing(); }
WriteStats Device::writeStats() const {
#ifdef VFS_ASYNC_TX
    if (runtime_) return runtime_->writer.stats();
#endif
    return lastWrites_;
}
void Device::hangup() {
    if (!runtime_) return;
    runtime_->hangup();
    lastWrites_=writeStats();
    delete runtime_;
    runtime_=nullptr;
}
Device::~Device() { hangup(); }
} // namespace vfs
