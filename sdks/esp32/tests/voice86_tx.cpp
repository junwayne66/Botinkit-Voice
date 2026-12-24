// Exercise the actual Session and writer. Only the ESP network call is substituted.
#include "vfs_session.hpp"
#include <cassert>
#include <chrono>
#include <condition_variable>
#include <cstring>
#include <mutex>
#include <string>
#include <vector>

using namespace std::chrono_literals;
struct Socket {
    std::mutex lock;
    std::condition_variable change;
    bool blocked=true, fail=false;
    std::vector<std::string> sent;
};
using esp_websocket_client_handle_t=Socket*;
#define pdMS_TO_TICKS(ms) (ms)
static int esp_websocket_client_send_bin(Socket* s,const char*,int len,int timeout) {
    std::unique_lock<std::mutex> guard(s->lock);
    assert(len==656 && timeout>100 && timeout<=1500);
    s->sent.emplace_back("pcm");
    s->change.notify_one();
    assert(s->change.wait_for(guard,2s,[&]{return !s->blocked;}));
    return s->fail ? 0 : len;
}
static int esp_websocket_client_send_text(Socket* s,const char* p,int len,int) {
    std::lock_guard<std::mutex> guard(s->lock);
    s->sent.emplace_back(p,len);
    s->change.notify_one();
    return len;
}
#include "hello.inc"
static int64_t esp_timer_get_time() {
    return std::chrono::duration_cast<std::chrono::microseconds>(
        std::chrono::steady_clock::now().time_since_epoch()).count();
}
#include "ws_writer.hpp"

static void dmaPriming() {
    vfs::Session s;
    vfs::Packet p{};
    assert(s.connected("vfs.v1","A",0) && s.text(hello,0));
    assert(s.next(p) && s.text(R"({"type":"conversation.started","session_id":"s1","conversation_id":"A"})",1));
    assert(s.next(p));
    assert(s.text(R"({"type":"response.created","session_id":"s1","conversation_id":"A","response_id":"r","item_id":"i","epoch":1})",2));
    vfs::Speaker frame{};
    uint8_t b[976]={0x12,0,0,0,1};
    for (unsigned i=0;i<7;++i) {
        b[2]=i==0;
        b[6]=uint8_t(i);
        b[8]=uint8_t(i*480);
        b[9]=uint8_t((i*480)>>8);
        assert(s.audio(b,sizeof b,10+20*i));
        if (!i) {
            assert(s.next(p) && !p.binary);
            std::string ack(reinterpret_cast<char*>(p.bytes),p.size);
            assert(ack.find("playback.ack")!=std::string::npos);
            assert(ack.find(R"("played_ms":0)")!=std::string::npos);
            assert(ack.find(R"("buffered_ms":20)")!=std::string::npos);
        }
        assert(!s.next(p));
        if (i!=6) assert(!s.speaker(frame));
    }
    assert(s.speaker(frame) && frame.epoch==1 && frame.n==480);
    s.cancel(145);
    assert(!s.speaker(frame));
    assert(!s.audio(b,sizeof b,150)); // delayed old media never restarts the track
}

int main() {
    dmaPriming();
    vfs::WsWriter tx;
    for (int run=0;run<3;++run) {
        Socket socket;
        socket.fail=run==1;
        assert(tx.start(&socket));
        vfs::Session call;
        assert(call.connected("vfs.v1","A",0));
        assert(call.text(hello,0));
        vfs::Packet ctrl{};
        assert(call.next(ctrl));
        assert(call.text(R"({"type":"conversation.started","session_id":"s1","conversation_id":"A"})",0));
        assert(call.next(ctrl));
        auto expect=[&](unsigned n) {
            std::unique_lock<std::mutex> guard(socket.lock);
            assert(socket.change.wait_for(guard,2s,[&]{return socket.sent.size()==n;}));
        };
        const int16_t pcm[320]{1};
        call.capture(pcm,0);
        assert(tx.pump(call));
        expect(1);
        // Radio busy for 30 capture periods. No duplicate write or blocking the owner.
        for (int i=1;i<=30;++i) {
            call.capture(pcm,20*i);
            assert(tx.pump(call));
        }
        if (run==2) call.mute(true,620);
        {
            std::lock_guard<std::mutex> guard(socket.lock);
            assert(socket.sent.size()==1);
            socket.blocked=false;
        }
        socket.change.notify_one();
        auto until=std::chrono::steady_clock::now()+2s;
        auto pump=[&](int count,bool ok){
            while (true) {
                assert(std::chrono::steady_clock::now()<until);
                if (!tx.pump(call)) {assert(!ok);return;}
                std::unique_lock<std::mutex> guard(socket.lock);
                if (ok && socket.change.wait_for(guard,1ms,[&]{return socket.sent.size()==size_t(count);})) return;
            }
        };
        pump(2,run!=1);
        if (run==0) pump(3,true);
        tx.stop();
        assert(tx.stats().failed==socket.fail && tx.stats().audioFrames==unsigned(!socket.fail));
        if (run==0) {
            assert(socket.sent[1].find("input_audio.gap")!=std::string::npos);
            assert(socket.sent[1].find("\"missing_samples\":9600")!=std::string::npos);
            assert(socket.sent[2].find("input_audio.started")!=std::string::npos);
        } else if (run==1) assert(socket.sent.size()==1);
        else assert(socket.sent[1].find("input_audio_mute.commit")!=std::string::npos);
    }
}
