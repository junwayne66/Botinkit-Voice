#include "vfs_session.hpp"
#include "cJSON.h"
#include <cassert>
#include <cmath>
#include <cstdio>
#include <fstream>
#include <string>
#include <vector>

using namespace vfs;
using Bytes = std::vector<uint8_t>;
static Bytes vector_file(const std::string& dir, const std::string& name) {
    std::ifstream f(dir + "/" + name + ".bin", std::ios::binary);
    assert(f);
    return {std::istreambuf_iterator<char>(f), {}};
}

static const char* hello = R"({"type":"session.created","session_id":"s1","resume_token":"t1","capabilities":{"input_audio":{"codecs":["pcm16"],"sample_rates":[16000],"chunk_period_ms":20},"output_audio":{"codecs":["pcm16"],"sample_rate":24000},"interaction_modes":["call"],"supports":{"session_resume":true,"playback_ack":true}}})";
static void event(Session& s, std::string type, std::string fields="", uint32_t ms=1000) {
    std::string text = R"({"session_id":"s1","conversation_id":"A","type":")" + type + "\"" + fields + "}";
    assert(s.text(text.c_str(), ms));
}
static std::string expect(Session& s, const char* type) {
    Packet p;
    assert(s.next(p) && !p.binary);
    std::string body((const char*)p.bytes, p.size);
    assert(body.find(type) != std::string::npos);
    assert(body.find(R"("conversation_id":"A")") != std::string::npos);
    return body;
}

static void setup(Session& s) {
    assert(s.connected("vfs.v1","A",1000));
    assert(s.text(hello,1000));
    assert(expect(s,"conversation.start").find("c-1") != std::string::npos);
    assert(!s.capturing());
    event(s,"conversation.started");
    assert(expect(s,"input_audio.started").find("c-2") != std::string::npos);
    assert(s.capturing());
}

static void progress(Session& s,const char* type,int seq,int position,const char* reason) {
    auto body=expect(s,type);
    auto* json=cJSON_Parse(body.c_str());
    auto field=[&](const char* key) { return cJSON_GetObjectItemCaseSensitive(json,key); };
    assert(json && std::string(cJSON_GetStringValue(field("response_id")))=="r1");
    assert(std::string(cJSON_GetStringValue(field("item_id")))=="i1");
    assert(cJSON_GetNumberValue(field("epoch"))==1);
    assert(cJSON_GetNumberValue(field("ack_seq"))==seq);
    assert(cJSON_GetNumberValue(field("played_ms"))==position);
    assert(cJSON_GetNumberValue(field("position_ms"))==position);
    assert(std::string(cJSON_GetStringValue(field("alignment")))=="estimated");
    assert(std::string(cJSON_GetStringValue(field("method")))=="dma_lower_bound");
    assert(std::string(cJSON_GetStringValue(field("reason")))==reason);
    cJSON_Delete(json);
}

static void captionsAndMedia(Bytes block) {
    auto capabilities=std::string(hello);
    capabilities.insert(capabilities.find("\"playback_ack\""),
                        R"("input_snapshots_v1":true,"board_markdown":true,)");
    Session headless;
    assert(headless.connected("vfs.v1","A",0));
    assert(headless.text(capabilities.c_str(),10));
    auto start=expect(headless,"conversation.start");
    assert(start.find("board_format")==std::string::npos &&
           start.find("input_snapshots_v1")!=std::string::npos);
    Captions c;
    Session s(&c);
    assert(s.connected("vfs.v1","A",0));
    assert(s.text(capabilities.c_str(),10));
    start=expect(s,"conversation.start");
    assert(start.find(R"("board_format":"markdown")")!=std::string::npos &&
           start.find(R"("input_snapshots_v1":true)")!=std::string::npos);
    event(s,"conversation.started");
    expect(s,"input_audio.started");
    int16_t pcm[320]{};
    s.capture(pcm,21);
    assert(!c.peak);
    pcm[8]=-32768;
    s.capture(pcm,41);
    assert(c.peak==32768 && c.captured_ms==41);
    const std::string delta="conversation.item.input_audio_transcription.delta";
    const std::string final="conversation.item.input_audio_transcription.completed";
    const std::string a=R"(,"input_epoch":0,"turn_id":"z","segment_id":"s1","stable_chars":0)";
    const std::string first=a+R"(,"revision":1,"text":"中火")";
    event(s,delta,first);
    assert(std::string(c.input)=="中火" && !c.final && !*c.board);
    auto version=c.changes;
    event(s,delta,first);
    assert(c.changes==version);
    event(s,delta,a+R"(,"revision":1,"text":"小火")");
    assert(c.revision_conflict && std::string(c.input)=="中火");
    event(s,delta,a+R"(,"revision":2,"text":"")");
    assert(!c.revision_conflict && !*c.input);
    const std::string next=R"(,"input_epoch":0,"turn_id":"z","segment_id":"s2","revision":3,"text":"中火，不，大火")";
    event(s,delta,next+R"(,"stable_chars":2)");
    assert(c.revision==3 && c.stable_chars==2 && std::string(c.segment)=="s2");
    event(s,delta,first);
    event(s,final,next);
    event(s,delta,a+R"(,"revision":4,"text":"stale")");
    assert(c.final && std::string(c.input)=="中火，不，大火");
    event(s,"turn.committed",R"(,"input_epoch":0,"turn_id":"z","revision":3)");
    const std::string ids=R"(,"response_id":"r1","item_id":"i1","epoch":1,"turn_id":"z","revision":3)";
    event(s,"response.created",ids);
    const std::string answer="response.output_audio_transcript.delta";
    const std::string board="response.board.display";
    event(s,answer,ids+R"(,"delta":"大")");
    event(s,answer,ids+R"(,"delta":"火")");
    assert(std::string(c.answer)=="大火" && !*c.board);
    event(s,board,ids+R"(,"format":"html","markdown":"ignored")");
    event(s,board,R"(,"response_id":"r1","item_id":"wrong","epoch":1,"turn_id":"z","revision":3,"format":"markdown","markdown":"wrong")");
    event(s,board,ids+R"(,"format":"markdown","markdown":"\u0000bad")");
    assert(!*c.board);
    event(s,board,ids+R"(,"format":"markdown","markdown":"# Plan\n1. next")");
    event(s,board,ids+R"(,"format":"markdown","markdown":"repeat")");
    assert(std::string(c.board)=="# Plan\n1. next");
    for (int i=0;i<3;++i) {
        block[2]=i==0; block[6]=i;
        block[8]=(480*i)&255; block[9]=480*i/256;
        assert(s.audio(block.data(),block.size(),1000+i*20));
    }
    Speaker frame;
    event(s,"barge_in.decision",R"(,"response_id":"r1","epoch":0,"action":"stop")");
    event(s,"barge_in.decision",R"(,"response_id":"other","epoch":1,"action":"stop")");
    assert(s.playing() && s.capturing());
    event(s,"barge_in.decision",ids+R"(,"action":"duck")");
    assert(s.speaker(frame) && frame.pcm[0]==-240);
    event(s,"barge_in.decision",ids+R"(,"action":"resume")");
    assert(s.speaker(frame) && frame.pcm[0]==-240);
    event(s,delta,R"(,"input_epoch":0,"turn_id":"a","segment_id":"n","revision":1,"text":"继续","stable_chars":0)");
    assert(std::string(c.input)=="继续" && !c.final);
    event(s,final,next);
    assert(std::string(c.input)=="继续");
    event(s,"barge_in.decision",ids+R"(,"action":"stop")");
    assert(!s.speaker(frame) && !s.playing() && s.capturing() && !*c.answer && !*c.board);
    event(s,answer,ids+R"(,"delta":"late")");
    event(s,board,ids+R"(,"format":"markdown","markdown":"late")");
    assert(!*c.answer && !*c.board);
    s.mute(true,1100);
    s.mute(false,1200);
    event(s,delta,first);
    assert(c.input_epoch==1 && !*c.input && !c.peak);
    event(s,delta,R"(,"input_epoch":1,"turn_id":"b","segment_id":"s","revision":1,"text":"新","stable_chars":0)");
    assert(std::string(c.input)=="新");
    event(s,"conversation.response_policy",R"(,"turn_id":"b","revision":1,"policy":"listen_only")");
    assert(c.listen_only);
    event(s,"conversation.response_policy",R"(,"turn_id":"c","revision":1,"policy":"normal")");
    assert(!c.listen_only);
    Packet pending;
    while (s.next(pending)) {}
    s.capture(pcm,1210);
    const std::string gap=R"(,"code":"input_gap","fatal":false,"input_epoch":1)";
    event(s,"error",gap);
    assert(expect(s,"input_audio.started").find(R"("epoch":2)")!=std::string::npos);
    assert(c.input_epoch==2 && !*c.input && !s.next(pending));
    event(s,"error",gap);
    event(s,"error",R"(,"code":"input_gap","fatal":false)");
    assert(!s.next(pending));
    s.capture(pcm,1240);
    assert(s.next(pending) && pending.binary && pending.bytes[4]==2 &&
           pending.bytes[6]==0 && pending.bytes[8]==0 && pending.bytes[2]==1);
    s.mute(true,1250);
    expect(s,"input_audio_mute.commit");
    event(s,"error",R"(,"code":"input_gap","fatal":false,"input_epoch":2)");
    assert(!s.capturing() && !s.next(pending));
    puts("PASS current input gap restarts once, old/wrong/muted gaps never reopen capture");
    event(s,"conversation.response_policy",R"(,"turn_id":"d","revision":1,"policy":"listen_only")",1260);
    assert(c.listen_only);
    s.lost(1300);
    assert(!c.listen_only && !s.capturing());
    assert(s.connected("vfs.v1","A",1400));
    expect(s,"session.resume");
    event(s,"session.created",R"(,"resumed":true)",1401);
    assert(!s.capturing());
    event(s,"session.ready",R"(,"muted":false,"policy":"listen_only")",1402);
    assert(c.listen_only && !s.capturing());
    expect(s,"input_audio_mute.commit");
    puts("PASS ready restores listen-only without lifting local mute");
    s.hangup(1500);
    assert(!*c.input && !*c.answer && !*c.board && !s.capturing());
    puts("PASS 04 negotiation, signal, replacement/final, stale turn, interruption, isolated board, unity gain during backchannel, mute");

    Session legacy(&c);
    setup(legacy);
    event(legacy,"response.created",ids);
    event(legacy,delta,first);
    event(legacy,board,ids+R"(,"format":"markdown","markdown":"not negotiated")");
    assert(!*c.input && !*c.board);
    event(legacy,final,ids+R"(,"text":"single")");
    assert(c.final && std::string(c.input)=="single");
    event(legacy,answer,ids+R"(,"delta":")"+std::string(3000,'a')+R"(")");
    event(legacy,answer,ids+R"(,"delta":")"+std::string(3000,'b')+R"(")");
    assert(c.answer_full && std::string(c.answer)==std::string(3000,'a'));
    legacy.lost(2200);
    assert(!*c.input && !*c.answer && !*c.board);
    puts("PASS unnegotiated single final, answer bound and disconnect cleanup");
}

int main(int argc,char** argv) {
    assert(argc == 2);
    const auto up = vector_file(argv[1],"uplink");
    auto down = vector_file(argv[1],"downlink");
    captionsAndMedia(down);
    const auto tail = vector_file(argv[1],"tail");
    Session s;
    setup(s);
    int16_t pcm[320];
    for(int i=0;i<320;++i) pcm[i]=i-160;
    Packet p;
    s.capture(pcm,1000);
    assert(s.next(p) && p.binary && Bytes(p.bytes,p.bytes+p.size)==up);
    const std::string ids = R"(,"response_id":"r1","item_id":"i1","epoch":1)";
    event(s,"response.created",ids);
    assert(s.audio(down.data(),down.size(),1000));
    assert(!s.audio(down.data(),down.size(),1000));
    Speaker part;
    assert(!s.speaker(part));
    assert(s.audio(tail.data(),tail.size(),1020));
    event(s,"response.done",ids+R"(,"status":"completed")");
    assert(s.speaker(part) && part.n==480 && part.pcm[0]==-240 && part.pcm[479]==239);
    s.drained(part.epoch,part.n,1050);
    assert(s.speaker(part) && part.n==64 && part.pcm[0]==-32 && part.pcm[63]==31);
    s.drained(part.epoch,part.n,1060);
    progress(s,"playback.stopped",1,22,"done");
    assert(!s.audio(down.data(),down.size(),1070));
    puts("PASS three shared vectors, short tail, duplicate and terminal");
    Session progressCase;
    setup(progressCase);
    event(progressCase,"response.created",ids);
    auto block=down;
    for (unsigned i=0;i<3;++i) {
        block[2]=i==0; block[6]=i;
        block[8]=(480*i)&255; block[9]=480*i/256;
        assert(progressCase.audio(block.data(),block.size(),1000+i*20));
    }
    event(progressCase,"response.done",ids+R"(,"status":"completed")");
    for (unsigned i=0;i<3;++i) {
        assert(progressCase.speaker(part));
        progressCase.drained(part.epoch,part.n,1080+i*20);
    }
    progress(progressCase,"playback.ack",1,40,"progress");
    progress(progressCase,"playback.stopped",2,60,"done");
    puts("PASS exact playback identifiers, sequence and both cursors");
    Session stale;
    setup(stale);
    stale.tick(6000);
    expect(stale,"session.heartbeat");
    stale.tick(11000);
    expect(stale,"session.heartbeat");
    event(stale,"session.heartbeat_ack",R"(,"t":6000)",11001);
    event(stale,"session.heartbeat_ack",R"(,"t":"11000")",11002);
    event(stale,"session.heartbeat_ack","",11003);
    stale.tick(16000);
    assert(!stale.capturing() && stale.state()==State::Offline);
    Session fresh;
    setup(fresh);
    fresh.tick(6000);
    fresh.tick(11000);
    event(fresh,"session.heartbeat_ack",R"(,"t":11000)",11001);
    fresh.tick(16000);
    assert(fresh.capturing());
    puts("PASS only a current numeric heartbeat acknowledgement resets misses");
    for (auto phase : {State::Idle,State::Hello,State::Starting}) {
        Session pending;
        if (phase==State::Idle) pending.mute(true,990);
        assert(pending.connected("vfs.v1","A",1000));
        if (phase==State::Hello) pending.mute(true,1001);
        assert(pending.text(hello,1002));
        expect(pending,"conversation.start");
        if (phase==State::Starting) pending.mute(true,1003);
        event(pending,"conversation.started","",1004);
        assert(pending.muted() && !pending.capturing());
        expect(pending,"input_audio_mute.commit");
        pending.capture(pcm,1020);
        assert(!pending.next(p));
        // The first actual stream after an initially muted call still owns epoch zero.
        pending.mute(false,1030);
        expect(pending,"input_audio_unmute.commit");
        assert(expect(pending,"input_audio.started").find(R"("epoch":0)")!=std::string::npos);
        pending.capture(pcm,1040);
        assert(pending.next(p) && p.binary && p.bytes[4]==0 && p.bytes[6]==0);
    }
    puts("PASS mute requested before connection, hello or conversation.started blocks first upload");
    for (auto phase : {State::Offline,State::Resuming,State::Sync}) {
        Session pending;
        setup(pending);
        pending.lost(2000);
        if (phase==State::Offline) pending.mute(true,2001);
        assert(pending.connected("vfs.v1","A",2100));
        expect(pending,"session.resume");
        if (phase==State::Resuming) pending.mute(true,2101);
        event(pending,"session.created",R"(,"resumed":true)",2102);
        if (phase==State::Sync) pending.mute(true,2103);
        event(pending,"session.ready",R"(,"muted":false)",2104);
        assert(pending.muted() && !pending.capturing());
        expect(pending,"input_audio_mute.commit");
        pending.capture(pcm,2120);
        assert(!pending.next(p));
        pending.mute(false,2130);
        expect(pending,"input_audio_unmute.commit");
        assert(expect(pending,"input_audio.started").find(R"("epoch":1)")!=std::string::npos);
    }
    puts("PASS mute held across offline, resume and sync, no stale PCM");
    for (auto type : {"response.done","response.output_audio.done"}) {
        for (auto status : {R"(,"status":"failed")",R"(,"status":"unexpected")",""}) {
            Session failure;
            setup(failure);
            event(failure,"response.created",ids);
            assert(failure.audio(down.data(),down.size(),1000));
            event(failure,type,ids+status);
            assert(!failure.speaker(part));
            progress(failure,"playback.stopped",1,0,"flush");
            assert(failure.capturing());
        }
    }
    puts("PASS failed, unknown or absent terminal status flushes rather than drains");
    for(int i=0;i<7;++i) s.capture(pcm,1100+i*20);
    assert(expect(s,"input_audio.gap").find(R"("missing_samples":2240)")!=std::string::npos);
    expect(s,"input_audio.started");
    assert(!s.next(p));
    s.capture(pcm,1240);
    assert(s.next(p) && p.binary && p.bytes[4]==1 && p.bytes[6]==0);
    s.mute(true,1400);
    expect(s,"input_audio_mute.commit");
    s.capture(pcm,1600);
    assert(!s.next(p) && !s.capturing());
    s.tick(6000);
    expect(s,"session.heartbeat");
    event(s,"session.heartbeat_ack",R"(,"t":6000)",6010);
    s.mute(false,6020);
    expect(s,"input_audio_unmute.commit");
    expect(s,"input_audio.started");
    s.capture(pcm,6040);
    assert(s.next(p) && p.binary && p.bytes[4]==2 && p.bytes[6]==0 && p.bytes[8]==0);
    puts("PASS bounded upload, gap, mute, heartbeat, fresh epoch");
    std::string second=R"(,"response_id":"r2","item_id":"i2","epoch":2)";
    event(s,"response.created",second);
    event(s,"output_audio_buffer.clear",ids);
    assert(!s.audio(down.data(),down.size(),6100));
    down[4]=2;
    assert(s.audio(down.data(),down.size(),6110));
    event(s,"output_audio_buffer.clear",second);
    assert(!s.speaker(part) && !s.audio(down.data(),down.size(),6120));
    expect(s,"playback.stopped");
    s.lost(7000);
    assert(!s.capturing() && !s.next(p));
    assert(s.connected("vfs.v1","A",37000));
    expect(s,"session.resume");
    assert(!s.capturing());
    event(s,"session.created",R"(,"resumed":true)",37001);
    event(s,"session.ready","",37002);
    expect(s,"input_audio.started");
    assert(s.capturing());
    s.lost(38000);
    assert(!s.connected("vfs.v1","A",68001) && !s.capturing());
    puts("PASS stale clear, late media, 30000/30001 ms recovery");
    Session interrupted;
    setup(interrupted);
    event(interrupted,"response.created",ids);
    interrupted.lost(2010);
    assert(interrupted.connected("vfs.v1","A",2012));
    expect(interrupted,"session.resume");
    event(interrupted,"session.created",R"(,"resumed":true,"resume_token":"tentative")",2013);
    expect(interrupted,"playback.stopped");
    interrupted.lost(2014);
    assert(interrupted.connected("vfs.v1","A",2015));
    const auto retry=expect(interrupted,"session.resume");
    assert(retry.find(R"("resume_token":"t1")")!=std::string::npos);
    assert(retry.find(R"("playback_pending":true)")!=std::string::npos);
    event(interrupted,"session.created",R"(,"resumed":true,"resume_token":"committed")",2016);
    assert(expect(interrupted,"playback.stopped").find("disconnect")!=std::string::npos);
    event(interrupted,"session.ready","",2017);
    expect(interrupted,"input_audio.started");
    assert(!interrupted.speaker(part));
    interrupted.lost(2018);
    assert(interrupted.connected("vfs.v1","A",2019));
    assert(expect(interrupted,"session.resume").find(R"("resume_token":"committed")")!=std::string::npos);
    Session offline;
    assert(offline.connected("vfs.v1","A",10));
    std::string noResume=hello;
    noResume.replace(noResume.find("true"),4,"false");
    assert(offline.text(noResume.c_str(),1000));
    expect(offline,"conversation.start");
    event(offline,"conversation.started");
    expect(offline,"input_audio.started");
    offline.lost(1020);
    assert(offline.state()==State::Closed && !offline.capturing() && !offline.next(p));
    puts("PASS disconnect accounting and no retry without resume capability");
    Session overflow;
    setup(overflow);
    event(overflow,"response.created",second);
    for (unsigned i=0;i<13;++i) {
        down[2]=(i==0); down[6]=i;
        down[8]=(480*i)&255; down[9]=480*i/256;
        assert(overflow.audio(down.data(),down.size(),1000+i*20)==(i<12));
    }
    expect(overflow,"response.cancel");
    expect(overflow,"playback.stopped");
    assert(!overflow.speaker(part) && overflow.capturing());
    puts("PASS playback overflow cancels only the old response");
    Session other;
    assert(!other.connected("other","A",10));
    Session wrong;
    assert(wrong.connected("vfs.v1","A",1000));
    std::string unsupported=hello;
    unsupported.replace(unsupported.find("16000"),5,"44100");
    assert(!wrong.text(unsupported.c_str(),1001) && !wrong.capturing());
    Session local;
    setup(local);
    local.capture(pcm,1020);
    local.hangup(1025);
    expect(local,"conversation.end");
    assert(!local.next(p) && !local.capturing());
    puts("PASS wrong subprotocol, incompatible capabilities, local hangup");
    for(int hz : {1000,10000}) {
        Converter resample;
        double power=0;
        for(int j=0;j<10;j++) {
            int16_t in[480];
            for(int i=0;i<480;++i) in[i]=int16_t(10000*std::sin(2*3.141592653589793*hz*i/24000));
            resample.convert(in,pcm);
            if(j) for(int16_t v : pcm) power+=double(v)*v;
        }
        double rms=std::sqrt(power/(320*9));
        assert(hz==1000 ? (rms>6900 && rms<7200) : rms<100);
        std::printf("PASS 24k->16k %d Hz rms=%.1f\n",hz,rms);
    }
    std::printf("Session bytes=%zu\n",sizeof(Session));
}
