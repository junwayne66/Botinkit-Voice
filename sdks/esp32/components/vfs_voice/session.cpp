#include "vfs_session.hpp"

#include "cJSON.h"
#include <algorithm>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <memory>
#include <new>

namespace vfs {
namespace {
uint16_t get16(const uint8_t* p) { return p[0] | (uint16_t(p[1])<<8); }
uint32_t get32(const uint8_t* p) { return get16(p) | (uint32_t(get16(p+2))<<16); }
void put16(uint8_t* p,uint16_t v) { p[0]=v; p[1]=v>>8; }
void put32(uint8_t* p,uint32_t v) { put16(p,v); put16(p+2,v>>16); }

const cJSON* field(const cJSON* j,const char* k) { return cJSON_GetObjectItemCaseSensitive(j,k); }
const char* str(const cJSON* j,const char* k) {
    auto* v=field(j,k);
    return cJSON_IsString(v) ? v->valuestring : "";
}
bool eq(const char* a,const char* b) { return std::strcmp(a,b)==0; }
int number(const cJSON* j,const char* k) {
    auto* v=field(j,k);
    return cJSON_IsNumber(v) && v->valuedouble==v->valueint ? v->valueint : -1;
}
template<size_t N> bool identifier(char (&dest)[N],const char* src) {
    // Serialized into bounded JSON without allowing escapes or separators.
    if (!src || !*src || std::strlen(src)>=N) return false;
    for (auto p=src; *p; ++p)
        if (*p<'!' || *p>'~' || *p=='"' || *p=='\\') return false;
    std::strcpy(dest,src);
    return true;
}
bool has(const cJSON* j,const char* key,const char* text) {
    const cJSON* item;
    cJSON_ArrayForEach(item,field(j,key))
        if (cJSON_IsString(item) && eq(item->valuestring,text)) return true;
    return false;
}
bool compatible(const cJSON* caps) {
    auto* in=field(caps,"input_audio");
    auto* out=field(caps,"output_audio");
    if (field(out,"chunk_period_ms") && number(out,"chunk_period_ms")!=20) return false;
    if (!has(in,"codecs","pcm16") || !has(out,"codecs","pcm16") ||
        number(in,"chunk_period_ms")!=20 || number(out,"sample_rate")!=24000 ||
        !has(caps,"interaction_modes","call") || cJSON_GetArraySize(field(caps,"required"))>0) return false;
    const cJSON* n;
    cJSON_ArrayForEach(n,field(in,"sample_rates"))
        if (cJSON_IsNumber(n) && n->valuedouble==16000) return true;
    return false;
}

// Pass literal UTF-8 only. LVGL labels neither interpret Markdown nor follow links.
bool displayText(const char* text) {
    auto* p=reinterpret_cast<const unsigned char*>(text);
    while (*p) {
        unsigned lead=*p++;
        if (lead<128) {
            if ((lead<32 && lead!='\n' && lead!='\t' && lead!='\r') || lead==127) return false;
            continue;
        }
        if (lead<0xc2 || lead>0xf4 || (lead==0xe0 && *p<0xa0) ||
            (lead==0xed && *p>=0xa0) || (lead==0xf0 && *p<0x90) ||
            (lead==0xf4 && *p>=0x90)) return false;
        for (unsigned n=lead<0xe0 ? 1 : lead<0xf0 ? 2 : 3;n;--n)
            if ((*p++ & 0xc0)!=0x80) return false;
    }
    return true;
}

void transcription(Captions& c,const cJSON* j,bool final,bool snapshots,char (&previous)[81]) {
    char turn[81]{},segment[81]{};
    const int rev=number(j,"revision");
    const int stable=number(j,"stable_chars");
    const char* text=str(j,"text");
    if (!identifier(turn,str(j,"turn_id")) || rev<0 || !cJSON_IsString(field(j,"text")) ||
        !displayText(text) || (snapshots && !identifier(segment,str(j,"segment_id"))) ||
        (!final && stable<0) || stable>int(std::strlen(text))) return;
    if (eq(c.turn,turn)) {
        if (rev<c.revision || (c.final && !final)) return;
        if (rev==c.revision) {
            if (!eq(text,c.input) || !eq(segment,c.segment)) {
                if (!c.revision_conflict) { c.revision_conflict=true; ++c.changes; }
                return;
            }
            if (c.revision_conflict || c.final || !final) return;
        }
    } else {
        // IDs are opaque. Ordered completed events close the turn; never sort IDs.
        if (eq(previous,turn)) return;
        std::strcpy(previous,c.turn);
    }
    std::strcpy(c.turn,turn);
    std::strcpy(c.segment,segment);
    std::strcpy(c.input,text); // a single snapshot fits the 4096-byte control envelope
    c.revision=rev;
    c.stable_chars=std::max(stable,0);
    c.final=final;
    c.revision_conflict=false;
    ++c.changes;
}
} // namespace

void Converter::convert(const int16_t in[480],int16_t out[320]) {
    convert10ms(in,out);
    convert10ms(in+240,out+160);
}

void Converter::convert10ms(const int16_t in[240],int16_t out[160]) {
    // Two phases, Blackman-windowed 6.6 kHz sinc at 24 kHz, Q15. Keep 32 past samples.
    static constexpr int16_t taps[2][33]={
        {0, 2, -9, -13, 55, 17, -180, 45, 422, -300, -780, 984, 1186, -2684, -1513, 10141, 18023, 10141, -1513, -2684, 1186, 984, -780, -300, 422, 45, -180, 17, 55, -13, -9, 2, 0},
        {0, 2, -1, -26, 21, 87, -111, -178, 357, 237, -869, -100, 1795, -605, -3632, 3590, 15926, 15676, 3423, -3353, -540, 1548, -83, -695, 182, 261, -123, -72, 52, 11, -11, 0, 0}
    };
    for (int i=0;i<160;++i) {
        int32_t sum=0;
        for (int k=0;k<33;++k) {
            int idx=(3*i)/2+k-32;
            sum+=int32_t(taps[i&1][k])*(idx<0 ? history_[32+idx] : in[idx]);
        }
        out[i]=int16_t(std::clamp<int32_t>(sum/32768,-32768,32767));
    }
    std::copy(in+208,in+240,history_);
}

void Session::clearMedia() {
    up_.clear();
    down_.clear();
    dropped_=0;
    playing_=ready_=draining_=tail_=false;
    ++flush_;
    if (captions_) {
        const auto changes=captions_->changes;
        new (captions_) Captions{};
        captions_->changes=changes+1;
    }
}

bool Session::reject() {
    clearMedia();
    control_.clear();
    state_=State::Closed;
    return false;
}

bool Session::send(const char* type,const char* fields) {
    if (control_.full()) return reject();
    auto& p=control_.push();
    int n=std::snprintf(reinterpret_cast<char*>(p.bytes),sizeof p.bytes,
        R"({"type":"%s","event_id":"c-%lu","session_id":"%s","conversation_id":"%s","ts_ms":%lu,"last_server_event_seq":%lu%s})",
        type,(unsigned long)++event_,session_,conversation_,(unsigned long)now_,(unsigned long)last_server_,fields);
    if (n<=0 || n>=int(sizeof p.bytes)) return reject();
    p.size=n;
    p.binary=false;
    return true;
}

bool Session::connected(const char* protocol,const char* conversation,uint32_t ms) {
    if (!protocol || !eq(protocol,"vfs.v1")) return reject();
    now_=last_beat_=ms;
    missed_=0;
    if (state_==State::Offline && can_resume_ && ms-disconnected_<=30000 &&
        conversation && eq(conversation,conversation_)) {
        state_=State::Resuming;
        pending_resume_[0]=0;
        char fields[512];
        std::snprintf(fields,sizeof fields,
            R"(,"resume_token":"%s","muted":%s,"outage_ms":%lu,"outage_source":"socket_error","outage_error_ms":0,"playback_pending":%s)",
            resume_,muted_?"true":"false",(unsigned long)(ms-disconnected_),stopped_offline_?"true":"false");
        return send("session.resume",fields);
    }
    if (state_!=State::Idle || !identifier(conversation_,conversation)) return reject();
    state_=State::Hello;
    return true;
}

void Session::activate(bool remoteMuted,const char* reason) {
    state_=State::Active;
    muted_|=remoteMuted;
    if (muted_) send("input_audio_mute.commit");
    else beginInput(reason);
}

void Session::beginInput(const char* reason) {
    up_.clear();
    if (have_input_) ++up_epoch_;
    have_input_=true;
    resetInput();
    up_seq_=0;
    up_ts_=dropped_=0;
    char fields[112];
    std::snprintf(fields,sizeof fields,R"(,"epoch":%u,"first_ts":0,"reason":"%s")",unsigned(up_epoch_),reason);
    send("input_audio.started",fields);
}

void Session::resetInput() {
    if (!captions_) return;
    previous_turn_[0]=0;
    auto& c=*captions_;
    c.input[0]=c.turn[0]=c.segment[0]=0;
    c.revision=-1;
    c.input_epoch=up_epoch_;
    c.stable_chars=c.peak=0;
    c.final=c.revision_conflict=false;
    ++c.changes;
}

bool Session::text(const char* json,uint32_t ms) {
    now_=ms;
    if (!json || std::strlen(json)>4096) return reject();
    std::unique_ptr<cJSON,decltype(&cJSON_Delete)> doc(cJSON_ParseWithOpts(json,nullptr,true),cJSON_Delete);
    auto* j=doc.get();
    auto* type=str(j,"type");
    if (!*type) return reject();
    if (state_==State::Hello) {
        auto* caps=field(j,"capabilities");
        if (!eq(type,"session.created") || !identifier(session_,str(j,"session_id")) ||
            !compatible(caps)) return reject();
        auto* supports=field(caps,"supports");
        playback_ack_=cJSON_IsTrue(field(supports,"playback_ack"));
        can_resume_=cJSON_IsTrue(field(supports,"session_resume")) && identifier(resume_,str(j,"resume_token"));
        // Voice barge-in and listen-only operate on headless devices too.
        snapshots_=cJSON_IsTrue(field(supports,"input_snapshots_v1"));
        board_allowed_=captions_ && cJSON_IsTrue(field(supports,"board_markdown"));
        state_=State::Starting;
        char fields[96];
        std::snprintf(fields,sizeof fields,R"(,"trigger":"call"%s%s)",
            snapshots_ ? R"(,"input_snapshots_v1":true)" : "",
            board_allowed_ ? R"(,"board_format":"markdown")" : "");
        return send("conversation.start",fields);
    }
    if (state_==State::Closed || state_==State::Offline || state_==State::Idle) return false;
    if (!eq(str(j,"session_id"),session_)) return reject();
    if (*str(j,"conversation_id") && !eq(str(j,"conversation_id"),conversation_)) return true;
    if (eq(type,"conversation.ended") || (eq(type,"error") && cJSON_IsTrue(field(j,"fatal")))) return reject();
    if (eq(type,"session.heartbeat_ack")) {
        const auto* t=field(j,"t");
        if (missed_ && cJSON_IsNumber(t) && t->valuedouble==last_beat_) missed_=0;
        return true;
    }
    if (state_==State::Resuming) {
        if (!eq(type,"session.created") || !cJSON_IsTrue(field(j,"resumed"))) return reject();
        state_=State::Sync;
        muted_|=cJSON_IsTrue(field(j,"muted"));
        if (stopped_offline_) {
            ts_=played_;
            report("playback.stopped","disconnect");
        }
        if (*str(j,"resume_token") && !identifier(pending_resume_,str(j,"resume_token"))) return reject();
        return true;
    }
    int index=number(j,"server_event_seq");
    if (index>=0) {
        if (uint32_t(index)<=last_server_) return send("control.ack");
        if (uint32_t(index)!=last_server_+1) {
            clearMedia();
            state_=State::Sync;
            return send("control.ack",R"(,"gap":true)");
        }
        last_server_=index;
    }
    if (state_==State::Sync) {
        if (eq(type,"session.snapshot")) {
            int base=number(j,"base_server_event_seq");
            if (base<0 || uint32_t(base)<last_server_) return reject();
            last_server_=base;
            muted_|=cJSON_IsTrue(field(j,"muted"));
        }
        if (!eq(type,"session.ready")) return true; // Never play state replay.
        if (!eq(str(j,"conversation_id"),conversation_)) return reject();
        // Before ready the server still owns the previous checkpoint.
        if (*pending_resume_) std::strcpy(resume_,pending_resume_);
        pending_resume_[0]=0;
        stopped_offline_=false;
        if (captions_ && snapshots_ && eq(str(j,"policy"),"listen_only")) {
            captions_->listen_only=true;
            ++captions_->changes;
        }
        activate(cJSON_IsTrue(field(j,"muted")),"resume");
    } else if (eq(type,"conversation.started") && state_==State::Starting) {
        if (!eq(str(j,"conversation_id"),conversation_)) return reject();
        if (cJSON_IsFalse(field(j,"input_snapshots_v1"))) snapshots_=false;
        activate(cJSON_IsTrue(field(j,"muted")),"call");
    } else if (state_==State::Active) {
        int e=number(j,"epoch");
        bool final=eq(type,"conversation.item.input_audio_transcription.completed");
        const bool belongs=eq(str(j,"conversation_id"),conversation_);
        const bool reply=playing_ && e==epoch_ && eq(str(j,"response_id"),response_);
        const bool visible=captions_ && belongs && !std::strstr(json,"\\u0000");
        if (eq(type,"error") && eq(str(j,"code"),"input_gap") && snapshots_ && belongs &&
            cJSON_IsFalse(field(j,"fatal")) && capturing() && number(j,"input_epoch")==up_epoch_) {
            if (up_epoch_==UINT16_MAX) return reject();
            beginInput("restart");
        } else if (eq(type,"conversation.response_policy") && visible && snapshots_) {
            const char* policy=str(j,"policy");
            if (eq(policy,"listen_only") || eq(policy,"normal")) {
                captions_->listen_only=eq(policy,"listen_only");
                ++captions_->changes;
            }
        } else if (final || eq(type,"conversation.item.input_audio_transcription.delta")) {
            if (!visible || !capturing()) return true;
            // The legacy provider attaches its single final to the active reply.
            // Negotiated snapshots can arrive before any response has been created.
            if (snapshots_ ? number(j,"input_epoch")!=up_epoch_ :
                (!final || !reply || !eq(str(j,"turn_id"),reply_turn_) || draining_)) return true;
            transcription(*captions_,j,final,snapshots_,previous_turn_);
        } else if (eq(type,"response.created")) {
            if (e<0 || e>65535 || !eq(str(j,"conversation_id"),conversation_)) return reject();
            if (have_epoch_ && uint16_t(e-epoch_)>=0x8000) return true;
            if (have_epoch_ && e==epoch_) return true;
            if (playing_) stop("flush");
            if (!identifier(response_,str(j,"response_id")) || !identifier(item_,str(j,"item_id"))) return reject();
            epoch_=e;
            have_epoch_=playing_=true;
            seq_=0;
            ts_=played_=ack_=0;
            if (captions_) {
                displayed_=false;
                reply_revision_=number(j,"revision");
                if (!identifier(reply_turn_,str(j,"turn_id"))) reply_turn_[0]=0;
                captions_->answer[0]=0;
                captions_->answer_full=false;
                ++captions_->changes;
            }
        } else if (reply && belongs) {
            if (eq(type,"response.done") || eq(type,"response.output_audio.done")) {
                const char* status=str(j,"status");
                if (eq(status,"cancelled") || eq(status,"truncated")) stop("interrupt");
                else if (!eq(status,"completed")) stop("flush");
                else if (played_==ts_) stop("done");
                else draining_=true;
            } else if (eq(type,"output_audio_buffer.clear") || eq(type,"response.cancel") ||
                       (eq(type,"barge_in.decision") && eq(str(j,"action"),"stop"))) stop("interrupt");
            // A candidate or backchannel must not change the playback gain.
            else if (visible && !draining_ && *reply_turn_ && reply_revision_>=0 &&
                     eq(str(j,"turn_id"),reply_turn_) && eq(str(j,"item_id"),item_) &&
                     number(j,"revision")==reply_revision_) {
                auto& c=*captions_;
                if (eq(type,"response.board.display") && board_allowed_ &&
                    !displayed_ && eq(str(j,"format"),"markdown")) {
                    const char* body=str(j,"markdown");
                    if (*body && displayText(body)) {
                        std::strcpy(c.board,body);
                        displayed_=true;
                        ++c.changes;
                    }
                } else if (eq(type,"response.output_audio_transcript.delta") && !c.answer_full) {
                    const char* delta=str(j,"delta");
                    if (*delta && displayText(delta)) {
                        auto used=std::strlen(c.answer);
                        if (std::strlen(delta)>=sizeof c.answer-used) c.answer_full=true;
                        else std::strcpy(c.answer+used,delta);
                        ++c.changes;
                    }
                }
            }
        }
    }
    return state_!=State::Closed;
}

void Session::capture(const int16_t samples[320],uint32_t ms) {
    if (!capturing()) return;
    now_=ms;
    if (captions_) {
        int peak=0;
        for (size_t i=0;i<320;++i) peak=std::max(peak,std::abs(int(samples[i])));
        captions_->peak=uint16_t(peak);
        captions_->captured_ms=ms;
    }
    if (up_.full()) {
        auto& dropped=up_.pop();
        if (!dropped_) gap_ts_=get32(dropped.bytes+8);
        dropped_+=320;
    }
    auto& p=up_.push();
    p.size=656; p.binary=true;
    auto* b=p.bytes;
    b[0]=0x11; b[1]=b[3]=0; b[2]=up_ts_==0 ? 1 : 0;
    put16(b+4,up_epoch_);
    put16(b+6,up_seq_++);
    put32(b+8,up_ts_);
    put32(b+12,ms);
    up_ts_+=320;
    for (size_t i=0;i<320;++i) put16(b+16+i*2,uint16_t(samples[i]));
}

void Session::captureGap(uint32_t ms,CaptureGap cause) {
    if (!capturing()) return;
    now_=ms;
    char fields[128];
    std::snprintf(fields,sizeof fields,R"(,"epoch":%u,"first_ts":%lu,"missing_samples":"unknown","reason":"%s")",
                  unsigned(up_epoch_),(unsigned long)(up_ts_-up_.size()*320-dropped_),
                  cause==CaptureGap::Dma ? "dma_overflow" : "congestion");
    if (send("input_audio.gap",fields)) beginInput("restart");
}

bool Session::next(Packet& output) {
    if (!control_.size() && dropped_) {
        // The LAN server discards its input buffer on a gap. Do not burst stale PCM.
        dropped_+=up_.size()*320;
        char fields[144];
        std::snprintf(fields,sizeof fields,R"(,"epoch":%u,"first_ts":%lu,"missing_samples":%lu,"reason":"congestion")",
                      unsigned(up_epoch_),(unsigned long)gap_ts_,(unsigned long)dropped_);
        if (send("input_audio.gap",fields)) beginInput("congestion");
    }
    if (control_.size()) output=control_.pop();
    else if (capturing() && up_.size()) output=up_.pop();
    else return false;
    return true;
}

bool Session::audio(const uint8_t* b,size_t len,uint32_t ms) {
    now_=ms;
    if (state_!=State::Active || !playing_ || draining_ || tail_ || !b ||
        len<=16 || len>976 || len%2 || b[0]!=0x12 || b[1] || b[3] ||
        (b[2]&~0x13) || get16(b+4)!=epoch_) return false;
    uint16_t n=(len-16)/2;
    auto diff=uint16_t(get16(b+6)-seq_);
    if (diff>=0x8000) return false;
    if (diff || get32(b+8)!=ts_ || (n!=480 && !(b[2]&2)) ||
        (ts_!=0 && (b[2]&1)) || down_.full()) {
        cancel(ms); // A discontinuity is never promoted to a played prefix.
        return false;
    }
    if (!ts_) {
        rx_={};
        rx_.epoch=epoch_;
        rx_.firstMs=ms;
    } else if (ms-rx_.lastMs>rx_.longestMs) rx_.longestMs=ms-rx_.lastMs;
    rx_.lastMs=ms;
    ++rx_.packets;
    rx_.samples+=n;
    auto& f=down_.push();
    if (down_.size()>rx_.highWater) rx_.highWater=uint32_t(down_.size());
    f.epoch=epoch_; f.n=n;
    for (unsigned i=0;i<n;++i) f.pcm[i]=int16_t(get16(b+16+i*2));
    ++seq_;
    ts_+=n;
    tail_=b[2]&2;
#ifdef VFS_ASYNC_TX
    // Prime credit only after accounting for the first packet, with zero played.
    if (rx_.packets==1) report("playback.ack","progress");
#endif
    return true;
}

bool Session::speaker(Speaker& frame) {
    if (!playing_ || !down_.size()) return false;
    // Keep the original queue and stop fence. Measured wireless packet
    // arrivals can pause for 100 ms while the media clock continues.
#ifdef VFS_ASYNC_TX
    constexpr unsigned warmFrames=7;
#else
    constexpr unsigned warmFrames=3;
#endif
    if (!ready_ && down_.size()<warmFrames && !tail_ && !draining_) return false;
    ready_=true;
    frame=down_.pop();
    // Apply only to the frame leaving the queue; resume preserves the original PCM.
    return true;
}

void Session::report(const char* type,const char* reason) {
    if (!playback_ack_) return;
    char fields[512];
    std::snprintf(fields,sizeof fields,
        R"(,"response_id":"%s","item_id":"%s","epoch":%u,"ack_seq":%lu,"played_ms":%lu,"position_ms":%lu,"buffered_ms":%lu,"reason":"%s","method":"dma_lower_bound","alignment":"estimated")",
        response_,item_,unsigned(epoch_),(unsigned long)++ack_,(unsigned long)(played_/24),
        (unsigned long)(played_/24),(unsigned long)((ts_-played_)/24),reason);
    send(type,fields);
}

void Session::drained(uint16_t e,uint16_t count,uint32_t ms) {
    if (!playing_ || e!=epoch_ || count>ts_-played_) return;
    now_=ms;
    auto old=played_;
    played_+=count;
    if (draining_ && played_==ts_) stop("done");
    else if (old/960!=played_/960) report("playback.ack","progress");
}

void Session::stop(const char* reason) {
    if (!playing_) return;
    playing_=ready_=draining_=tail_=false;
    down_.clear();
    ++flush_;
    if (captions_ && !eq(reason,"done")) {
        captions_->answer[0]=0;
        if (displayed_) captions_->board[0]=0;
        ++captions_->changes;
    }
    ts_=played_;
    report("playback.stopped",reason);
}

void Session::tick(uint32_t ms) {
    now_=ms;
    if (state_==State::Offline && ms-disconnected_>30000) reject();
    if (state_==State::Idle || state_==State::Offline || state_==State::Closed) return;
    if (state_!=State::Active) {
        if (ms-last_beat_>=5000) lost(ms);
        return;
    }
    if (ms-last_beat_<5000) return;
    if (missed_>=2) { lost(ms); return; }
    ++missed_;
    last_beat_=ms;
    char fields[40];
    std::snprintf(fields,sizeof fields,R"(,"t":%lu)",(unsigned long)ms);
    send("session.heartbeat",fields);
}

void Session::mute(bool value,uint32_t ms) {
    if (state_==State::Closed || value==muted_) return;
    // Honor mute immediately, but require an active call to reopen capture.
    if (!value && state_!=State::Active) return;
    now_=ms;
    muted_=value;
    if (value) resetInput();
    up_.clear();
    dropped_=0;
    if (state_!=State::Active) return;
    if (!send(value?"input_audio_mute.commit":"input_audio_unmute.commit")) return;
    if (!value) beginInput("unmute");
}

void Session::cancel(uint32_t ms) {
    if (!playing_) return;
    now_=ms;
    char fields[176];
    std::snprintf(fields,sizeof fields,R"(,"response_id":"%s","epoch":%u,"reason":"interrupt")",
                  response_,unsigned(epoch_));
    if (send("response.cancel",fields)) stop("interrupt");
}

void Session::hangup(uint32_t ms) {
    if (state_==State::Closed) return;
    now_=ms;
    control_.clear();
    stop("hangup");
    clearMedia();
    if (*session_) send("conversation.end",R"(,"reason":"hangup")");
    state_=State::Closed;
}

void Session::lost(uint32_t ms) {
    if (state_==State::Closed || state_==State::Offline) return;
    stopped_offline_|=playing_;
    clearMedia();
    control_.clear();
    if (state_==State::Active) disconnected_=ms;
    if (can_resume_ && (state_==State::Active || state_==State::Resuming || state_==State::Sync))
        state_=State::Offline;
    else state_=State::Closed;
}

} // namespace vfs
