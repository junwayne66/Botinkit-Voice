// The default suite is device independent. --prepare checks the current route
// without starting the engine, requesting permission or collecting samples.
#import "Audio.m"
#include <assert.h>
#include <stdio.h>

static void testCaptureBacklog(void) {
    VoiceAudio *audio=[VoiceAudio new];
    VoiceStorage *storage=[audio valueForKey:@"storage"];
    AudioState *state=&storage->state;
    NSMutableArray *local=[NSMutableArray array];
    float block[blockSamples]={0};
    [audio capture:YES generation:1];
    // Six WebKit stalls of 116–175 ms were observed during one silent interval.
    for (unsigned packets=1; packets<=12; ++packets) {
        for (unsigned i=0; i<packets; ++i) {
            block[0]=(i+1)/32.f;
            acceptMic(state,block,blockSamples);
        }
        unsigned seen=0, ticks=0, pendingWrites=1;
        while (seen<packets) {
            [local removeAllObjects];
            NSDictionary *batch=[audio drainCaptured:local];
            NSArray *frames=batch[@"frames"];
            assert(!batch[@"gap"] && frames.count && local.count==frames.count);
            // One in flight, two 10 ms bridge ticks before the socket drains.
            pendingWrites+=frames.count;
            assert(pendingWrites<=5);
            if (++ticks%2==0) pendingWrites=0;
            for (NSDictionary *f in frames) {
                NSData *pcm=[[NSData alloc] initWithBase64EncodedString:f[@"pcm"] options:0];
                assert(pcm.length==640 && ((const int16_t *)pcm.bytes)[0]==(seen+1)*1024);
                ++seen;
            }
            assert([batch[@"pending"] unsignedIntValue]==packets-seen);
        }
        assert(![audio drainCaptured:local]);
    }
    // Two 760 ms UI stalls. Capture continues while a slower consumer
    // catches up. Check PCM order as well as packet counts through wrap.
    unsigned sent=0, read=0;
    for (int stall=0; stall<2; stall++) {
        for (int i=0;i<38;i++) {
            block[0]=++sent/256.f;
            acceptMic(state,block,blockSamples);
        }
        for (int tick=0; read<sent; tick++) {
            assert(tick<28);
            if (tick%2) {
                block[0]=++sent/256.f;
                acceptMic(state,block,blockSamples);
            }
            [local removeAllObjects];
            NSDictionary *batch=[audio drainCaptured:local];
            NSArray *frames=batch[@"frames"];
            assert(!batch[@"gap"] && frames.count>0 && frames.count<=2 && frames.count==local.count);
            for (NSDictionary *f in frames) {
                NSData *pcm=[[NSData alloc] initWithBase64EncodedString:f[@"pcm"] options:0];
                ++read;
                assert(pcm.length==640 && ((const int16_t *)pcm.bytes)[0]==read*128);
            }
            assert([batch[@"pending"] unsignedIntValue]==sent-read);
        }
    }
    for (int i=0;i<38;i++) acceptMic(state,block,blockSamples);
    assert([[[audio drainCaptured:local] objectForKey:@"pending"] unsignedIntValue]>0);
    [audio capture:NO generation:0];
    [audio capture:YES generation:2];
    assert(![audio drainCaptured:local]);
    for (int i=0;i<slots+1;i++) acceptMic(state,block,blockSamples);
    NSDictionary *gap=[audio drainCaptured:local];
    assert([gap[@"gap"] boolValue] && !gap[@"frames"] && [gap[@"generation"] intValue]==2);
    assert(!atomic_load(&state->gate));
    [audio capture:YES generation:3];
    acceptMic(state,block,blockSamples);
    assert([[[audio drainCaptured:local] objectForKey:@"frames"] count]==1);
}

// One 99 ms receive interval was measured during continuous 20 ms playout.
// Use the next 10 ms render tick for arrivals, with no time compression.
static void testPlayoutJitter(void) {
    VoiceAudio *audio=[VoiceAudio new];
    VoiceStorage *storage=[audio valueForKey:@"storage"];
    AudioState *state=&storage->state;
    int16_t pcm[480];
    float out[240];
    int packet=0, played=0, empty=0;
    for (int ms=0; ms<700; ms+=10) {
        while (packet<24 && packet*20<=ms && (packet<12 || ms>=320)) {
            for (int i=0;i<480;i++) pcm[i]=packet*480+i+1;
            assert([audio enqueue:[NSData dataWithBytes:pcm length:sizeof(pcm)]]);
            ++packet;
        }
        render(state,out,240);
        if (!out[0]) {
            if (played && played<24*480) ++empty;
            continue;
        }
        for (int i=0;i<240;i++) assert((int)(out[i]*32768)==++played);
    }
    fprintf(stderr,"100 ms interpacket gap: %d samples, %d empty ticks\n",played,empty);
    assert(played==24*480 && !empty);
    assert([audio flush]==played);
    NSData *one=[NSData dataWithBytes:pcm length:sizeof(pcm)];
    assert([audio enqueue:one]);
    render(state,out,240);
    assert(!out[0] && ![audio flush]);
    render(state,out,240);
    assert(!out[0]);
    assert([audio enqueue:one]);
    [audio finish];
    render(state,out,240);
    assert((int)(out[0]*32768)==pcm[0]);
    assert([audio flush]==240);
    render(state,out,240);
    assert(!out[0]);
}

// Drive the actual virtual-input filter using a delayed copy of digital TTS.
// The independent near-end signal must survive double talk and a generation
// reset must clear the preprocessor's overlap, even with the same device.
static void testVirtualFilter(void) {
    VoiceStorage *storage=[VoiceStorage new];
    AudioState *s=&storage->state;
    VoiceFilter filter={0};
    assert(prepareFilter(&filter));
    int16_t previous[4][blockSamples]={0};
    unsigned seed=5;
    double before=0,after=0,near=0,output=0;
    float speaker[480];
    double tail=0, localTail=0;
    int16_t local[blockSamples];
    for (int k=0;k<500;k++) {
        uint64_t start=atomic_load(&s->written);
        for (int i=0;i<480;i++) {
            seed=seed*1664525u+1013904223u;
            atomic_store(&s->play[(start+i)%capacity],(int16_t)((int)(seed>>17)-16384));
        }
        atomic_store(&s->written,start+480);
        render(s,speaker,480);
        MicFrame p={.referenceEnd=atomic_load(&s->emitted)};
        for (int i=0;i<blockSamples;i++) {
            int16_t echo=previous[k%4][i]/5;
            previous[k%4][i]=(int16_t)(speaker[i*3/2]*32768);
            int16_t voice=k>=320 && k<420?(int16_t)(4300*sin(.085*i+.27*k)):0;
            // A virtual device can stop returning playback abruptly.
            p.pcm[i]=k>=460 ? 0 : echo+voice;
            if (k>=220 && k<320) before+=(double)echo*echo;
            if (k>=330) near+=(double)voice*voice;
        }
        // Train without the digital guard, then exercise the full chain on
        // double talk, an exact playback copy, then bit-exact silence.
        if (k<320) filterInput(&filter,s,&p,false,local);
        else processInput(&filter,s,&p,local);
        for (int i=0;i<blockSamples;i++) {
            double energy=(double)p.pcm[i]*p.pcm[i];
            if (k>=220 && k<320) after+=energy;
            if (k>=330 && k<420) output+=energy;
            if (k>=423) {
                tail+=energy;
                localTail+=(double)local[i]*local[i];
            }
        }
    }
    printf("Synthetic 80 ms path: echo %.1f dB, mixed/near %.1f dB\n",
           10*log10((after+1)/before),10*log10((output+1)/near));
    assert(before>0 && after<.10*before && near>0 && output>.1*near);
    fprintf(stderr,"After double talk: uplink %.0f local %.0f energy\n",tail,localTail);
    assert(tail==0 && localTail==0);
    assert(prepareFilter(&filter));
    MicFrame silent={0};
    processInput(&filter,s,&silent,local);
    for (int i=0;i<blockSamples;i++) assert(silent.pcm[i]==0 && local[i]==0);
    releaseFilter(&filter);
}

// The last reply has already drained before a virtual device returns it.
// Use the rendered samples, including a second delayed path, with a real
// near-end component during only the middle of the returned audio.
static void testDelayedReturn(bool filtered) {
    enum { delay = 156, played = 100 };
    VoiceStorage *storage=[VoiceStorage new];
    AudioState *s=&storage->state;
    VoiceFilter f={0};
    assert(prepareFilter(&f));
    int16_t history[played][blockSamples], local[blockSamples];
    float speaker[480];
    Fvad *vad=fvad_new();
    assert(vad && !fvad_set_sample_rate(vad,16000) && !fvad_set_mode(vad,2));
    int falseSpeech=0, nearSpeech=0;
    unsigned seed=17;
    double echo=0, escaped=0, near=0, mixed=0;
    for (int k=0;k<delay+played;k++) {
        if (k<played) {
            for (int i=0;i<480;i++) {
                seed=seed*1664525u+1013904223u;
                atomic_store(&s->play[k*480+i],(int16_t)((int)(seed>>17)-16384));
            }
            atomic_store(&s->written,(k+1)*480);
        }
        render(s,speaker,480);
        if (k<played) for (int i=0;i<blockSamples;i++) history[k][i]=(int16_t)(speaker[i*3/2]*32768);
        int t=k-delay;
        MicFrame p={.referenceEnd=atomic_load(&s->emitted)};
        for (int i=0;i<blockSamples;i++) {
            int copy=t>=0 ? history[t][i]/8 : 0;
            if (t>=2) copy+=history[t-2][i]/20;
            if (filtered && t>=0) {
                int16_t *a=history[t];
                copy=(int)lrint(.05*(.7*a[i]+.3*a[i?i-1:0])+(t>=1?.012*history[t-1][i]:0)
                                +(t>=2?.005*history[t-2][i]:0));
            }
            int voice=t>=30 && t<65 ? (int)(2200*sin(.095*(t*blockSamples+i))) : 0;
            p.pcm[i]=copy+voice;
            echo+=(double)copy*copy;
            near+=(double)voice*voice;
        }
        processInput(&f,s,&p,local);
        int decision=detectSpeech(vad,&f,p.pcm);
        assert(decision>=0);
        if (t<30 || t>=80) falseSpeech+=decision;
        if (t>=32 && t<65) nearSpeech+=decision;
        for (int i=0;i<blockSamples;i++) {
            double value=(double)p.pcm[i]*p.pcm[i];
            if (t>=32 && t<65) mixed+=value;
            if ((t>=4 && t<30) || t>=69) escaped+=value;
        }
    }
    fvad_free(vad);
    fprintf(stderr,"Filtered=%d false=%d near=%d\n",filtered,falseSpeech,nearSpeech);
    assert(!falseSpeech && nearSpeech>=30);
    fprintf(stderr,"Delayed echo %.1f dB, mixed/near %.1f dB\n",
            10*log10((escaped+1)/echo),10*log10((mixed+1)/near));
    assert(echo>0 && escaped<(filtered ? .1 : .001)*echo && near>0 && mixed>.1*near);
    releaseFilter(&f);
}

// After a capture restart, two similar-strength paths can already overlap.
// Neither path alone identifies the source, but their joint fit does.
static void testDelayedPair(void) {
    VoiceStorage *storage=[VoiceStorage new];
    AudioState *s=&storage->state;
    VoiceFilter filter={0};
    assert(prepareFilter(&filter));
    float speaker[480];
    unsigned seed=19;
    for (int i=0;i<1440;i++) {
        seed=seed*1664525u+1013904223u;
        atomic_store(&s->play[i],(int16_t)((int)(seed>>17)-16384));
    }
    atomic_store(&s->written,1440);
    for (int i=0;i<160;i++) render(s,speaker,480);
    MicFrame p={.referenceEnd=atomic_load(&s->emitted)};
    for (int i=0;i<blockSamples;i++) {
        int j=i*3/2;
        p.pcm[i]=(int16_t)lrint(.07*atomic_load(&s->play[960+j])+.05*atomic_load(&s->play[j]));
    }
    assert(alignedCopy(&filter,s,&p));
    assert(filter.realignments==1 && filter.offset>3*24000);
    releaseFilter(&filter);
}

// Pitch can match at unrelated points in playback. Do not subtract from a
// near-end word unless the matched source advances with the microphone.
static void testReferenceContinuity(void) {
    VoiceStorage *storage=[VoiceStorage new];
    AudioState *s=&storage->state;
    VoiceFilter filter={0};
    float speaker[480];
    unsigned seed=37;
    for (int i=0;i<2880;i++) {
        seed=seed*1664525u+1013904223u;
        atomic_store(&s->play[i],(int16_t)((int)(seed>>17)-16384));
    }
    atomic_store(&s->written,2880);
    for (int i=0;i<4;i++) render(s,speaker,480);
    // The output callback advances by two blocks, then none.
    const int offset[]={0,960,1440};
    for (int k=0;k<3;k++) {
        if (k==1) for (int j=0;j<2;j++) render(s,speaker,480);
        MicFrame p={.referenceEnd=atomic_load(&s->emitted)};
        for (int i=0;i<blockSamples;i++) {
            seed=seed*1664525u+1013904223u;
            int16_t y=atomic_load(&s->play[offset[k]+i*3/2]);
            p.pcm[i]=(int16_t)(y+((int)(seed>>17)-16384)/3);
        }
        assert(!alignedCopy(&filter,s,&p));
        assert(filter.aligned==(k==2 ? 1440 : 0));
    }
}

int main(int argc, const char **argv) {
    @autoreleasepool {
        if (argc == 2 && !strcmp(argv[1], "--local-voice")) {
            VoiceAudio *host = [VoiceAudio new];
            for (NSString *voice in @[@"Tingting", @"Meijia", @"alloy", @"cancel"]) {
                __block int count = 0;
                BOOL cancel = [voice isEqual:@"cancel"];
                [host prepareName:@"你的登记称呼是，样例甲。" voice:voice completion:^(NSData *pcm) {
                    count++;
                    int peak = 0;
                    const int16_t *samples = pcm.bytes;
                    for (NSUInteger i=0; i<pcm.length/2; i++) peak = MAX(peak, abs((int)samples[i]));
                    assert(NSThread.isMainThread);
                    assert(cancel ? pcm == nil : (pcm.length > 12000 && peak > 200));
                    printf("local %s: %zu samples, peak %d\n",voice.UTF8String, pcm.length/2, peak);
                }];
                if (cancel) [host flush];
                NSDate *deadline = [NSDate dateWithTimeIntervalSinceNow:6];
                while (!count && deadline.timeIntervalSinceNow > 0) {
                    [NSRunLoop.mainRunLoop runUntilDate:[NSDate dateWithTimeIntervalSinceNow:0.01]];
                }
                assert(count == 1);
            }
            [host stop];
            return 0;
        }
        if (argc == 2 && !strcmp(argv[1], "--prepare")) {
            AudioDeviceID device;
            UInt32 transport;
            assert(defaultInput(&device,&transport));
            if (transport==kAudioDeviceTransportTypeVirtual) {
                puts("Virtual input: no audio queue opened without a user-initiated call");
                return 0;
            }
            VoiceAudio *audio = [VoiceAudio new];
            AVAudioEngine *graph = [audio prepareGraph];
            assert(graph && !graph.isRunning);
            AVAudioFormat *near = [graph.inputNode outputFormatForBus:0];
            AVAudioFormat *far = [graph.outputNode inputFormatForBus:0];
            assert(near.sampleRate == 16000 && near.channelCount == 1 && [near isEqual:far]);
            assert([graph.mainMixerNode inputFormatForBus:0].sampleRate == 24000);
            assert(graph.inputNode.isVoiceProcessingEnabled && !graph.inputNode.isVoiceProcessingBypassed);
            [audio stop];
            printf("VP graph prepared: matched 16 kHz mono, 24 kHz source, engine not started\n");
            return 0;
        }
        testCaptureBacklog();
        testPlayoutJitter();
        testVirtualFilter();
        testDelayedReturn(false);
        testDelayedReturn(true);
        testDelayedPair();
        testReferenceContinuity();
        VoiceStorage *storage = [VoiceStorage new];
        AudioState *s = &storage->state;
        float input[blockSamples] = {0}, output[480];
        StartupProbe startup={0};
        acceptMic(s,NULL,1600);
        assert(!atomic_load(&s->produced) && atomic_load(&s->inputClock)==1600);
        assert(!progressed(&startup,1600,0,.1));
        assert(!progressed(&startup,3200,2400,.2));
        assert(!progressed(&startup,3200,4800,.3));
        assert(!progressed(&startup,4800,7200,.4));
        assert(progressed(&startup,6400,9600,.5));
        StartupProbe stalled={0};
        assert(!progressed(&stalled,192,192,.1));
        assert(!progressed(&stalled,512,672,.2));
        assert(!progressed(&stalled,768,1056,.3));
        assert(!progressed(&stalled,2400,3456,.4));
        assert(progressed(&stalled,4000,5856,.5));
        atomic_store(&s->gate,1);
        input[0]=.5f;
        acceptMic(s,input,70);
        atomic_store(&s->gate,0);
        acceptMic(s,input,blockSamples);
        assert(!atomic_load(&s->produced));
        atomic_store(&s->gate,2);
        acceptInput(s,NULL,blockSamples,0);
        acceptInput(s,NULL,blockSamples,1);
        assert(!atomic_load(&s->produced));
        memset(input,0,sizeof(input));
        acceptMic(s,input,blockSamples);
        assert(s->packet[0].generation==2 && s->packet[0].pcm[0]==0 && !s->partial);

        // Independent excitation and delayed, attenuated playback, including
        // wrap-around of both rings. A pending frame alone is not a reference.
        unsigned seed=1337;
        for (unsigned i=0;i<capacity;i++) {
            seed=seed*1664525u+1013904223u;
            atomic_store(&s->play[i],(int16_t)((int)(seed>>16)-32768));
        }
        atomic_store(&s->written,capacity);
        MicFrame mic={0};
        int rejected=0,mixed=0,reflections=0,nearSpeech=0;
        for (int k=0;k<100;k++) {
            render(s,output,480);
            if(k<6)continue;
            mic.referenceEnd=atomic_load(&s->emitted);
            int at=(k-6)*480;
            for (int i=0;i<blockSamples;i++) {
                mic.pcm[i]=(int16_t)(atomic_load(&s->play[at+i*3/2])*.15);
            }
            if (playbackCopy(s,&mic)) rejected++;
            for (int i=0;i<blockSamples;i++) mic.pcm[i]+=(int16_t)(1800*sin(.106*i));
            if (!playbackCopy(s,&mic)) mixed++;
            if (at<720) continue;
            // Two copies of the same playout, delayed 120 and 150 ms.
            for (int i=0;i<blockSamples;i++) {
                int j=at+i*3/2;
                mic.pcm[i]=(int16_t)lrint(.050*atomic_load(&s->play[j])+.018*atomic_load(&s->play[j-720]));
            }
            if (playbackCopy(s,&mic)) reflections++;
            for (int i=0;i<blockSamples;i++) mic.pcm[i]+=(int16_t)(240*sin(.106*i));
            if (!playbackCopy(s,&mic)) nearSpeech++;
        }
        assert(rejected==94 && mixed==94);
        fprintf(stderr,"Two paths: digital copies %d/92, mixed preserved %d/92\n",reflections,nearSpeech);
        assert(reflections==92 && nearSpeech==92);
        mic.referenceEnd=480;
        assert(!playbackCopy(s,&mic));
        render(s,output,480);
        for(int i=0;i<480;i++)assert(output[i]==0);
        printf("Mac audio: delayed copy %d/94, mixed preserved %d/94, mute generation + silence OK\n",rejected,mixed);
    }
}
