#include "ws206_audio.hpp"
#include "audio_stream.hpp"

#include <array>
#include <cassert>
#include <cstdio>
#include <cstring>
#include <string>

using namespace vfs;

namespace {
using Input = std::array<int16_t, 480>;

void event(Session& session, const char* type, const std::string& fields = "") {
    const auto json = std::string(R"({"session_id":"s1","conversation_id":"A","type":")")
                    + type + "\"" + fields + "}";
    assert(session.text(json.c_str(), 1000));
}

std::string control(Session& session, const char* type) {
    Packet packet;
    assert(session.next(packet) && !packet.binary);
    const std::string json(reinterpret_cast<const char*>(packet.bytes), packet.size);
    assert(json.find(std::string(R"("type":")") + type + "\"") != std::string::npos);
    return json;
}

void setup(Session& session) {
    assert(session.connected("vfs.v1", "A", 1000));
    assert(session.text(
        R"({"type":"session.created","session_id":"s1","capabilities":{)"
        R"("input_audio":{"codecs":["pcm16"],"sample_rates":[16000],"chunk_period_ms":20},)"
        R"("output_audio":{"codecs":["pcm16"],"sample_rate":24000},"interaction_modes":["call"],)"
        R"("supports":{"playback_ack":true}}})", 1000));
    control(session, "conversation.start");
    event(session, "conversation.started");
    control(session, "input_audio.started");
}

void empty(Session& session) {
    Packet packet;
    assert(!session.next(packet));
}

uint16_t le16(const uint8_t* p) {
    return uint16_t(p[0]) | (uint16_t(p[1]) << 8);
}

uint32_t le32(const uint8_t* p) {
    return le16(p) | (uint32_t(le16(p + 2)) << 16);
}

void upload(Session& session, uint16_t epoch, uint16_t seq, uint32_t stamp,
            uint32_t ms, const int16_t (&pcm)[320]) {
    Packet packet;
    assert(session.next(packet) && packet.binary && packet.size == 16 + sizeof(pcm));
    assert(packet.bytes[0] == 0x11 && packet.bytes[2] == (seq == 0));
    assert(le16(packet.bytes + 4) == epoch && le16(packet.bytes + 6) == seq);
    assert(le32(packet.bytes + 8) == stamp && le32(packet.bytes + 12) == ms);
    for (size_t i = 0; i < 320; ++i)
        assert(le16(packet.bytes + 16 + i * 2) == uint16_t(pcm[i]));
    empty(session);
}

void feed(CaptureStream& capture, Session& session, const Input& input,
          size_t offset, size_t bytes, uint32_t ms) {
    assert(capture.enabled() && bytes <= capture.writableBytes());
    const auto* pcm = reinterpret_cast<const uint8_t*>(input.data());
    std::memcpy(capture.writeData(), pcm + offset, bytes);
    capture.commit(session, bytes, ms);
}

void captureFrames() {
    Session session;
    setup(session);
    CaptureStream capture;
    capture.setEnabled(session.capturing());
    Converter reference;
    constexpr size_t block = 120 * sizeof(int16_t);
    for (uint16_t seq = 0; seq < 2; ++seq) {
        Input input;
        for (size_t i = 0; i < input.size(); ++i)
            input[i] = int16_t(int(i * 53) - 13500 + seq * 5000);
        const uint32_t ms = 1020 + seq * 20;
        feed(capture, session, input, 0, 17, ms - 16);
        empty(session);
        feed(capture, session, input, 17, block - 17, ms - 15);
        empty(session);
        feed(capture, session, input, block, block, ms - 10);
        empty(session);
        feed(capture, session, input, 2 * block, block, ms - 5);
        empty(session);
        assert(capture.writableBytes() == block);
        feed(capture, session, input, 3 * block, block, ms);
        int16_t expected[320];
        reference.convert(input.data(), expected);
        upload(session, 0, seq, seq * 320, ms - 21, expected);
    }
}

void captureDiscontinuities() {
    Session session;
    setup(session);
    CaptureStream capture;
    capture.setEnabled(session.capturing());
    Input signal, silence{};
    signal.fill(12000);
    const int16_t zero[320]{};
    for (uint16_t epoch = 1; epoch <= 2; ++epoch) {
        const uint32_t ms = 1100 * epoch;
        feed(capture, session, signal, 0, sizeof(signal), ms);
        feed(capture, session, signal, 0, sizeof(signal) / 2, ms + 10);
        if (epoch == 1) {
            capture.gap(session, ms + 11);
            assert(control(session, "input_audio.gap").find(R"("reason":"dma_overflow")")
                   != std::string::npos);
        } else {
            session.mute(true, ms + 11);
            capture.setEnabled(session.capturing());
            assert(!capture.enabled() && capture.writableBytes() == sizeof(signal));
            control(session, "input_audio_mute.commit");
            empty(session);
            session.mute(false, ms + 12);
            capture.setEnabled(session.capturing());
            control(session, "input_audio_unmute.commit");
        }
        control(session, "input_audio.started");
        empty(session);
        assert(capture.writableBytes() == sizeof(silence));
        feed(capture, session, silence, 0, sizeof(silence) - 1, ms + 30);
        empty(session);
        feed(capture, session, silence, sizeof(silence) - 1, 1, ms + 31);
        upload(session, epoch, 0, 0, ms + 10, zero);
    }
}

void downlink(Session& session, uint8_t epoch, uint8_t seq, size_t count, bool tail, int16_t base) {
    std::array<uint8_t, 976> packet{};
    packet[0] = 0x12;
    packet[2] = (seq == 0 ? 1 : 0) | (tail ? 2 : 0);
    packet[4] = epoch;
    packet[6] = seq;
    const unsigned stamp = seq * 480;
    packet[8] = stamp & 255;
    packet[9] = stamp >> 8;
    for (size_t i = 0; i < count; ++i) {
        const uint16_t sample = uint16_t(base + int(i));
        packet[16 + i * 2] = sample & 255;
        packet[17 + i * 2] = sample >> 8;
    }
    assert(session.audio(packet.data(), 16 + count * 2, 1020));
}

const char* firstReply = R"(,"response_id":"r1","item_id":"i1","epoch":1)";
const char* nextReply = R"(,"response_id":"r2","item_id":"i2","epoch":2)";

void finished(Session& session, const char* reply) {
    event(session, "response.done", std::string(reply) + R"(,"status":"completed")");
}

void stopped(Session& session, const char* reply, const char* reason, unsigned played) {
    const auto json = control(session, "playback.stopped");
    assert(json.find(std::string(reply).substr(1)) != std::string::npos);
    assert(json.find(std::string(R"("reason":")") + reason + "\"") != std::string::npos);
    for (const char* key : {"\"played_ms\":", "\"position_ms\":"})
        assert(json.find(key + std::to_string(played) + ",") != std::string::npos);
    assert(json.find(R"("method":"dma_lower_bound","alignment":"estimated")") != std::string::npos);
    empty(session);
}

void playbackTail() {
    Session session;
    setup(session);
    PlaybackStream playback;
    event(session, "response.created", firstReply);
    assert(!playback.sync(session));
    downlink(session, 1, 0, 480, false, -480);
    assert(!playback.prepare(session));
    downlink(session, 1, 1, 121, true, 500);
    finished(session, firstReply);
    assert(playback.prepare(session) && playback.readableBytes() == 960);
    const auto* first = playback.readData();
    for (size_t i = 0; i < 480; ++i)
        assert(le16(first + 2 * i) == uint16_t(int(i) - 480));
    playback.consume(137, UINT32_MAX - 3);
    playback.drain(session, UINT32_MAX - 2, 1040);
    assert(playback.prepare(session) && playback.readData() == first + 137 &&
           playback.readableBytes() == 823);
    playback.consume(823, UINT32_MAX - 2); // Fence wraps to 1.
    assert(playback.prepare(session) && playback.readableBytes() == 480);
    const auto* tail = playback.readData();
    for (size_t i = 0; i < 240; ++i)
        assert(le16(tail + 2 * i) == (i < 121 ? 500 + i : 0));
    playback.consume(480, UINT32_MAX - 1); // Fence wraps to 2.
    assert(!playback.prepare(session));
    playback.drain(session, 0, 1050);
    assert(session.playing());
    empty(session);
    playback.drain(session, 1, 1055);
    assert(session.playing());
    empty(session);
    playback.drain(session, 2, 1060);
    assert(!session.playing());
    stopped(session, firstReply, "done", 25); // 601 real samples, with no receipt for padding.
    assert(playback.sync(session) && !playback.sync(session));
}

void playbackSwitch() {
    Session session;
    setup(session);
    PlaybackStream playback;
    event(session, "response.created", firstReply);
    for (uint8_t seq = 0; seq < 3; ++seq)
        downlink(session, 1, seq, 480, false, 2000);
    assert(playback.prepare(session));
    playback.consume(playback.readableBytes(), 10);
    playback.drain(session, 11, 1040); // One receipt waiting, one queued, one partial write.
    assert(playback.prepare(session));
    playback.consume(playback.readableBytes(), 11);
    assert(playback.prepare(session));
    playback.consume(101, 11);
    event(session, "response.created", nextReply);
    stopped(session, firstReply, "flush", 0);
    assert(playback.sync(session) && !playback.sync(session));
    assert(!playback.readableBytes() && !playback.prepare(session));
    downlink(session, 2, 0, 48, true, -96);
    finished(session, nextReply);
    assert(playback.prepare(session) && playback.readableBytes() == 240 &&
           le16(playback.readData()) == uint16_t(-96));
    playback.consume(playback.readableBytes(), 12);
    playback.drain(session, 15, 1060);
    assert(session.playing());
    empty(session);
    playback.drain(session, 16, 1065);
    assert(!session.playing());
    stopped(session, nextReply, "done", 2);
}

class TestBus final : public voice_board::Bus206 {
public:
    bool enabled=false;
    bool refuseCapture=false;
    unsigned reads=0, writes=0, flushes=0, stops=0, attempts=0;
    int16_t front=0;
    int readResult=block, writeResult=37;
    uint32_t completed=0;
    bool callKeyPressed() const override { return false; }
    bool capture(bool on) override {
        ++attempts;
        if (refuseCapture) return false;
        enabled=on;
        return true;
    }
    int read(Input* dst, size_t n) override {
        assert(enabled && n<=block);
        if (readResult>0 && readResult<=int(n)) {
            for (int i=0; i<readResult; ++i)
                dst[i]={front,int16_t(31000-i),int16_t(front/2),int16_t(-17000+i)};
        }
        ++reads;
        return readResult;
    }
    int write(const Output* src, size_t n) override {
        assert(n==block);
        for (size_t i=0;i<n;++i)
            assert(src[i].left==int(i)+2000 && src[i].right==src[i].left);
        ++writes;
        return writeResult; // default: stop during a partially submitted stereo block
    }
    bool flushOutput() override { ++flushes; return true; }
    uint32_t completedBlocks() const override { return completed; }
    void shutdown() override { enabled=false; ++stops; }
};

void mutedStartupFailure() {
    TestBus bus;
    voice_board::Audio206 audio(bus);
    Session s;
    setup(s);
    s.mute(true,1001);
    bus.refuseCapture=true;
    assert(!audio.service(s,1002));
    bus.refuseCapture=false;
    assert(audio.service(s,1003));
    assert(bus.attempts==2 && bus.stops==1 && !bus.enabled && !bus.reads);
    audio.shutdown();
    assert(bus.stops==2);
    std::puts("PASS 206: failed muted startup releases bus and cannot latch active");
}

void restartWithRunningCounter() {
    TestBus bus;
    bus.readResult=0;
    bus.writeResult=TestBus::block;
    voice_board::Audio206 audio(bus);
    Session a;
    setup(a);
    event(a,"response.created",firstReply);
    downlink(a,1,0,TestBus::block,true,2000);
    finished(a,firstReply);
    bus.completed=99;
    assert(audio.service(a,1000) && bus.writes==1);
    audio.shutdown(); // The old fence must not acknowledge the next call.

    Session b;
    setup(b);
    for (bus.completed=100;bus.completed<=109;++bus.completed) {
        assert(audio.service(b,1020));
        empty(b); // Includes the previous fence and silent DMA completions.
    }
    event(b,"response.created",firstReply);
    downlink(b,1,0,TestBus::block,true,2000);
    finished(b,firstReply);
    assert(audio.service(b,1040) && bus.writes==2);
    bus.completed+=TestBus::descriptors-1;
    assert(audio.service(b,1055) && b.playing());
    empty(b);
    ++bus.completed;
    assert(audio.service(b,1060) && !b.playing());
    stopped(b,firstReply,"done",5);
    audio.shutdown();
    std::puts("PASS 206 restart: old fence and silent completions credit nothing; one new block credits 5 ms");
}

void factoryVoicePath() {
    TestBus bus;
    voice_board::Audio206 audio(bus);
    Session session;
    assert(audio.service(session,1000) && !bus.enabled);
    setup(session);
    for (unsigned i=0; i<4; ++i) assert(audio.service(session,1006+i*5));
    int16_t silent[320]{};
    upload(session,0,0,0,1000,silent);
    bus.front=30000;
    event(session,"response.created",firstReply);
    for (uint8_t i=0;i<3;++i) downlink(session,1,i,480,false,2000);
    assert(audio.service(session,1026) && bus.writes==1 && bus.reads==5);
    event(session,"barge_in.decision",std::string(firstReply)+R"(,"action":"stop")");
    stopped(session,firstReply,"interrupt",0);
    for (unsigned i=0; i<3; ++i) assert(audio.service(session,1031+i*5));
    assert(bus.flushes==1 && bus.writes==1 && bus.reads==8);
    Input signal;
    signal.fill(22500);
    Converter filter;
    int16_t expected[320];
    filter.convert(signal.data(),expected);
    upload(session,0,1,320,1020,expected);
    session.mute(true,1042);
    assert(audio.service(session,1045) && !bus.enabled && bus.reads==8);
    audio.shutdown();
    audio.shutdown();
    assert(bus.stops==1);
    std::printf("PASS 206: simulated 4-slot RX, stereo TX, stop, mute. Audio206 bytes=%zu\n",sizeof(audio));
}

void rawInputObservation() {
    TestBus bus;
    struct Observation {
        const TestBus& bus;
        unsigned calls=0;
    } observation{bus};
    voice_board::Audio206 audio(bus, [](const voice_board::Bus206::Input* frames, size_t count, void* context) {
        auto& observed=*static_cast<Observation*>(context);
        ++observed.calls;
        assert(count==size_t(observed.bus.readResult));
        for (size_t i=0; i<count; ++i) {
            assert(frames[i].mic1==observed.bus.front && frames[i].mic2==observed.bus.front/2);
            assert(frames[i].reference==31000-int(i) && frames[i].unused==-17000+int(i));
        }
    }, &observation);
    Session session;
    assert(audio.service(session,1000) && bus.reads==0 && observation.calls==0);
    setup(session);
    bus.front=30000;
    bus.readResult=TestBus::block/2;
    assert(audio.service(session,1003) && observation.calls==1);
    bus.readResult=0;
    assert(audio.service(session,1004) && observation.calls==1);
    bus.readResult=TestBus::block;
    for (unsigned i=0; i<3; ++i) assert(audio.service(session,1006+i*5));
    bus.readResult=TestBus::block/2;
    assert(audio.service(session,1021) && observation.calls==5);
    Input signal;
    signal.fill(22500);
    Converter filter;
    int16_t expected[320];
    filter.convert(signal.data(),expected);
    upload(session,0,0,0,1000,expected);

    bus.readResult=-1;
    assert(audio.service(session,1022) && observation.calls==5);
    control(session,"input_audio.gap");
    control(session,"input_audio.started");
    bus.readResult=-2;
    assert(!audio.service(session,1023) && observation.calls==5);
    bus.readResult=TestBus::block+1;
    assert(!audio.service(session,1024) && observation.calls==5);
    const auto reads=bus.reads;
    session.mute(true,1025);
    assert(audio.service(session,1026) && bus.reads==reads && observation.calls==5);
    session.mute(false,1027);
    bus.readResult=TestBus::block;
    assert(audio.service(session,1028) && observation.calls==6);
    session.lost(1029);
    assert(audio.service(session,1030) && !bus.enabled && observation.calls==6);
    std::puts("PASS 206 raw observation: four slots, valid read lengths, capture gating and unchanged mix");
}

} // namespace

int main() {
    factoryVoicePath();
    rawInputObservation();
    captureFrames();
    captureDiscontinuities();
    std::puts("PASS capture: 5 ms blocks, 320-sample packets, history, gap and mute resets");
    playbackTail();
    playbackSwitch();
    mutedStartupFailure();
    restartWithRunningCounter();
    std::puts("PASS playback: partial writes, tail padding, generation flush and DMA counter wrap");
    std::puts("Host PCM and simulated completion counts only. Hardware DMA is unverified.");
}
