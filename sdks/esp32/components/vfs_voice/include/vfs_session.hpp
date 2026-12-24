#pragma once

#include <cstddef>
#include <cstdint>

namespace vfs {

struct Packet {
    uint8_t bytes[976];
    uint16_t size;
    bool binary;
};
struct Speaker {
    int16_t pcm[480];
    uint16_t n;
    uint16_t epoch;
};

// 480 mono samples at 24 kHz yield one 320-sample upload at 16 kHz.
class Converter {
    int16_t history_[32]{};
public:
    void convert(const int16_t in[480], int16_t out[320]);
    void convert10ms(const int16_t in[240], int16_t out[160]);
};

template<typename T, size_t N>
class Ring {
    T data_[N]{};
    size_t head_=0, count_=0;
public:
    size_t size() const { return count_; }
    bool full() const { return count_==N; }
    void clear() { head_=count_=0; }
    T& push() { return data_[(head_+count_++)%N]; }
    T& pop() {
        T& value=data_[head_];
        head_=(head_+1)%N;
        --count_;
        return value;
    }
};

enum class State { Idle, Hello, Starting, Active, Offline, Resuming, Sync, Closed };
enum class CaptureGap { Dma, Processing };

// Optional owner-task storage. No screen, font or UI library is needed by Session.
// Text is never a playback receipt. stable_chars is server metadata, not a byte index.
struct Captions {
    char input[4097]{}, answer[4097]{}, board[4097]{};
    char turn[81]{}, segment[81]{};
    int revision=-1, stable_chars=0;
    uint16_t input_epoch=0;
    bool final=false, revision_conflict=false, answer_full=false, listen_only=false;
    uint32_t changes=0, captured_ms=0;
    uint16_t peak=0;
};

// All calls are serialized by the owner task. The WSS callback only queues messages.
struct PlaybackRx {
    uint32_t firstMs=0, lastMs=0, longestMs=0, packets=0, samples=0, highWater=0;
    uint16_t epoch=0;
};

class Session {
public:
    explicit Session(Captions* captions=nullptr): captions_(captions) {}
    State state() const { return state_; }
    bool capturing() const { return state_==State::Active && !muted_; }
    uint16_t inputEpoch() const { return up_epoch_; }
    bool muted() const { return muted_; }
    bool playing() const { return playing_; }
    bool outputComplete() const { return tail_ || draining_; }
    const PlaybackRx& receivedAudio() const { return rx_; }
    uint32_t flushSerial() const { return flush_; }
    bool connected(const char* protocol, const char* conversation, uint32_t ms);
    bool text(const char* json, uint32_t ms);
    bool audio(const uint8_t* bytes, size_t len, uint32_t ms);
    void capture(const int16_t samples[320], uint32_t first_ms);
    void captureGap(uint32_t ms, CaptureGap cause=CaptureGap::Dma);
    bool next(Packet& output);
    bool speaker(Speaker& frame);
    void drained(uint16_t epoch, uint16_t count, uint32_t ms);
    void tick(uint32_t ms);
    void mute(bool value, uint32_t ms);
    void cancel(uint32_t ms);
    void hangup(uint32_t ms);
    void lost(uint32_t ms);
private:
    Captions* captions_;
    char reply_turn_[81]{}, previous_turn_[81]{};
    int reply_revision_=-1;
    bool snapshots_=false, board_allowed_=false, displayed_=false;
    State state_=State::Idle;
    char session_[81]{}, conversation_[81]{}, response_[81]{}, item_[81]{}, resume_[321]{}, pending_resume_[321]{};
    uint32_t event_=0, last_server_=0, last_beat_=0, disconnected_=0, now_=0;
    uint8_t missed_=0;
    bool muted_=false, can_resume_=false, playback_ack_=false, stopped_offline_=false;
    uint16_t up_epoch_=0, up_seq_=0, epoch_=0, seq_=0;
    uint32_t up_ts_=0, dropped_=0, gap_ts_=0, ts_=0, played_=0, flush_=0, ack_=0;
    bool have_input_=false, have_epoch_=false, playing_=false, draining_=false, tail_=false, ready_=false;
    Ring<Packet,5> up_;
    Ring<Packet,8> control_;
    Ring<Speaker,12> down_;
    PlaybackRx rx_;
    bool send(const char* type, const char* fields="");
    void activate(bool remoteMuted,const char* reason);
    void beginInput(const char* reason);
    void report(const char* type, const char* reason);
    void stop(const char* reason);
    void clearMedia();
    void resetInput();
    bool reject();
};

} // namespace vfs
