#import "Audio.h"
#import <AVFoundation/AVFoundation.h>
#import <AudioToolbox/AudioToolbox.h>
#import <CoreAudio/CoreAudio.h>
#import <os/log.h>
#include <fvad.h>
#include <speex/speex_echo.h>
#include <speex/speex_preprocess.h>
#include <stdatomic.h>
#include <math.h>

// WebKit can stall for 760 ms while Core Audio keeps capturing. Store up
// to 1.28 s without delaying a healthy stream. Two batches + one in flight
// still fit the five-frame socket budget. Retain AEC history through catch-up.
enum { blockSamples = 320, maxBatch = 2, slots = 64, capacity = 48000,
       referenceSamples = 7 * 24000, referenceWindow = 7680, maxEchoOffset = 5 * 24000, echoLead = 2400 };
_Static_assert(referenceSamples >= slots * 480 + referenceWindow + maxEchoOffset + echoLead,
               "AEC history must cover the oldest queued microphone frame");

typedef struct {
    int16_t pcm[blockSamples];
    uint32_t generation;
    uint64_t referenceEnd;
} MicFrame;

// No Objective-C messages, allocation or waits on the two real-time paths.
typedef struct {
    Fvad *vad;
    _Atomic uint32_t gate;
    uint32_t active, partial;
    _Atomic uint64_t inputClock, produced, consumed;
    _Atomic uint32_t overrun;
    _Atomic bool inputFailed;
    MicFrame packet[slots];
    _Atomic int16_t play[capacity], reference[referenceSamples];
    _Atomic uint64_t emitted;
    _Atomic uint64_t written, rendered, startAt;
    uint64_t base;
    // Last two-path fit. Only the consumer touches these four scalars.
    int delayA, delayB;
    double gainA, gainB;
} AudioState;

static void acceptInput(AudioState *s, const float *samples, uint32_t count, uint32_t gen) {
    atomic_fetch_add_explicit(&s->inputClock, count, memory_order_relaxed);
    if (!gen || gen!=atomic_load(&s->gate)) return;
    if (gen != s->active) {
        s->partial = 0;
        s->active = gen;
    }
    uint64_t head = atomic_load(&s->produced);
    for (uint32_t i=0; i<count; ++i) {
        if (head - atomic_load(&s->consumed) >= slots) {
            atomic_store(&s->overrun, gen);
            return;
        }
        MicFrame *p = &s->packet[head % slots];
        float x = fmaxf(-32768, fminf(32767, samples[i] * 32768));
        p->pcm[s->partial++] = (int16_t)lrintf(x);
        if (s->partial == blockSamples) {
            p->generation = gen;
            p->referenceEnd = atomic_load(&s->emitted);
            s->partial=0;
            atomic_store(&s->produced, ++head);
        }
    }
}

static void acceptMic(AudioState *s, const float *samples, uint32_t count) {
    acceptInput(s,samples,count,atomic_load(&s->gate));
}

static void fillOutput(AudioState *s, float *out, uint32_t count) {
    memset(out,0,count*sizeof(float));
    uint64_t cursor = atomic_load(&s->rendered);
    uint64_t end = atomic_load(&s->written);
    if (end < atomic_load(&s->startAt) || end <= cursor) return;
    uint32_t used = (uint32_t)MIN(end-cursor,count);
    for (uint32_t i=0;i<used;i++) {
        out[i] = atomic_load_explicit(&s->play[(cursor+i)%capacity],memory_order_relaxed) / 32768.f;
    }
    // A concurrent flush owns the cursor. Never roll it back or requeue the old reply.
    if (!atomic_compare_exchange_strong(&s->rendered,&cursor,cursor+used)) {
        memset(out,0,count*sizeof(float));
    }
}

static void render(AudioState *s, float *out, uint32_t count) {
    fillOutput(s,out,count);
    // Preserve only the digital output (including real gaps), not enqueued PCM.
    uint64_t base=atomic_load(&s->emitted);
    for (uint32_t i=0;i<count;i++) {
        atomic_store_explicit(&s->reference[(base+i)%referenceSamples],(int16_t)(out[i]*32768.f),memory_order_relaxed);
    }
    atomic_store(&s->emitted,base+count);
}

// Separate from the acoustic canceller. Only suppress a digital copy if the
// rendered signal explains >=99.5% of the microphone frame's energy.
typedef struct {
    const int16_t *source;
    double gain, explained;
} PlaybackTap;

static PlaybackTap findTap(const double *x, double power, const int16_t *reference, int length) {
    PlaybackTap best={0};
    for (int at=0;at+480<=length;at++) {
        const int16_t *source=reference+at;
        // Fit the locked delay in full. Elsewhere, screen 17 samples first.
        for (int stride=length-at==echoLead ? 1 : 19;stride>=1;stride-=18) {
            double cross=0, xx=0, yy=0;
            for (int i=0;i<blockSamples;i+=stride) {
                double y=source[i*3/2];
                cross+=x[i]*y; xx+=x[i]*x[i]; yy+=y*y;
            }
            if (!yy || !xx) break;
            if (stride!=1) {
                if (cross*cross < .5*xx*yy) break;
                continue;
            }
            double fit=cross*cross/yy;
            if (fit>best.explained) best=(PlaybackTap){source,cross/yy,fit};
            if (fit>=.995*power) return best;
        }
    }
    return best;
}

static bool playbackCopyAt(AudioState *s, const MicFrame *p, uint64_t end, int *matched, double *best) {
    if (end<480 || atomic_load(&s->emitted)-end>referenceSamples-referenceWindow) return false;
    double x[blockSamples], power=0;
    for (int i=0;i<blockSamples;i++) {
        x[i]=p->pcm[i];
        power+=x[i]*x[i];
    }
    if (!power) return false;
    // All searches run on the consumer outside the real-time callbacks.
    int16_t reference[referenceWindow];
    int length=(int)MIN(end,referenceWindow);
    for (int i=0;i<length;i++) {
        reference[i]=atomic_load_explicit(&s->reference[(end-length+i)%referenceSamples],memory_order_relaxed);
    }
    // Repeating syllables have many similar correlation peaks. A prior fit
    // is useful only if it explains the current frame independently.
    if (s->delayA && MAX(s->delayA,s->delayB)<=length) {
        double error=0;
        for (int i=0;i<blockSamples;i++) {
            int j=length+i*3/2;
            double diff=x[i]-s->gainA*reference[j-s->delayA]-s->gainB*reference[j-s->delayB];
            error+=diff*diff;
        }
        if (error<=.005*power) {
            if (matched) *matched=s->delayA;
            return true;
        }
    }
    PlaybackTap first=findTap(x,power,reference,length);
    if (matched && first.explained>=.75*power && (!best || first.explained>*best)) {
        *matched=(int)(reference+length-first.source);
        if (best) *best=first.explained;
    }
    if (first.explained>=.995*power) return true;
    if (first.explained<.60*power) return false;
    // At the already established delay a secondary reflection can weaken
    // the first tap. Keep that alignment, never silence on it alone.
    if (matched && !best && end<p->referenceEnd && abs((int)(reference+length-first.source)-echoLead)<=2)
        *matched=(int)(reference+length-first.source);
    // A second delayed copy can survive VP. Fit the residual only, excluding
    // energy shared by the two delays. Never gate a turn based on volume.
    for (int i=0;i<blockSamples;i++) x[i]-=first.gain*first.source[i*3/2];
    double residual=power-first.explained;
    PlaybackTap second=findTap(x,residual,reference,length);
    if (!second.source) return false;
    double aa=0, ab=0, bb=0;
    for (int i=0;i<blockSamples;i++) {
        double a=first.source[i*3/2], b=second.source[i*3/2];
        aa+=a*a; ab+=a*b; bb+=b*b;
    }
    double independent=bb-ab*ab/aa;
    if (independent<.01*bb) return false;
    double extra=second.explained*bb/independent;
    if (extra<.80*residual || first.explained+extra<.995*power) return false;
    s->delayA=(int)(reference+length-first.source);
    s->delayB=(int)(reference+length-second.source);
    s->gainB=second.gain*bb/independent;
    s->gainA=first.gain-s->gainB*ab/aa;
    if (matched) *matched=s->delayA;
    return true;
}

static bool playbackCopy(AudioState *s, const MicFrame *p) {
    return playbackCopyAt(s,p,p->referenceEnd,NULL,NULL);
}

// The virtual input and hardware output need not advance in lockstep. Keep a
// continuous reference across callback jitter, anchored to rendered samples.
typedef struct {
    SpeexEchoState *echo;
    SpeexPreprocessState *noise;
    uint64_t cursor, expectedTap;
    int16_t lastClean[blockSamples];
    int offset, aligned;
    double lastPower, power, independent, vadGain;
    unsigned search, realignments, copies;
} VoiceFilter;

static void releaseFilter(VoiceFilter *f) {
    if (f->copies || f->realignments) {
        os_log_info(OS_LOG_DEFAULT, "VoiceAudio reference shift_ms=%{public}d alignments=%{public}u copies=%{public}u",
                    f->offset/24,f->realignments,f->copies);
    }
    if (f->noise) speex_preprocess_state_destroy(f->noise);
    if (f->echo) speex_echo_state_destroy(f->echo);
    *f=(VoiceFilter){0};
}

static bool prepareFilter(VoiceFilter *f) {
    releaseFilter(f);
    int rate=16000, denoise=1, attenuation=-14;
    f->echo=speex_echo_state_init(blockSamples,rate/5);
    f->noise=speex_preprocess_state_init(blockSamples,rate);
    return f->echo && f->noise &&
        !speex_echo_ctl(f->echo,SPEEX_ECHO_SET_SAMPLING_RATE,&rate) &&
        !speex_preprocess_ctl(f->noise,SPEEX_PREPROCESS_SET_DENOISE,&denoise) &&
        !speex_preprocess_ctl(f->noise,SPEEX_PREPROCESS_SET_NOISE_SUPPRESS,&attenuation) &&
        !speex_preprocess_ctl(f->noise,SPEEX_PREPROCESS_SET_ECHO_STATE,f->echo);
}

// While the adaptive filter converges, remove only the component that
// still tracks the same strong playback path. Independent speech remains.
static void removeResidual(AudioState *s, int16_t *clean, uint64_t start) {
    double xx=0,yy=0,xy=0;
    int16_t path[blockSamples];
    for (int i=0;i<blockSamples;i++) {
        path[i]=atomic_load_explicit(&s->reference[(start+i*3/2)%referenceSamples],memory_order_relaxed);
        double x=clean[i], y=path[i];
        xx+=x*x; yy+=y*y; xy+=x*y;
    }
    if (xy*xy<=.45*xx*yy) return;
    double gain=xy/yy;
    for (int i=0;i<blockSamples;i++)
        clean[i]=(int16_t)lrint(fmax(-32768,fmin(32767,clean[i]-gain*path[i])));
}

static void filterInput(VoiceFilter *f, AudioState *s, MicFrame *p, bool silence, int16_t *local) {
    int16_t far[blockSamples]={0}, clean[blockSamples];
    uint64_t end=p->referenceEnd-f->offset;
    if (end>=480 && atomic_load(&s->emitted)-end<referenceSamples-1440) {
        if (!f->cursor || f->cursor+480>end || end-f->cursor>1440) {
            f->cursor=end>=960?end-960:end-480;
        }
        for (int i=0;i<blockSamples;i++) {
            far[i]=atomic_load_explicit(&s->reference[(f->cursor+i*3/2)%referenceSamples],memory_order_relaxed);
        }
        f->cursor+=480;
    }
    // Learn from the actual microphone. Feeding zero for a detected copy
    // would put the adaptive filter's inverted echo back into the uplink.
    speex_echo_cancellation(f->echo,p->pcm,far,clean);
    if (silence) memset(clean,0,sizeof(clean));
    else if (f->aligned) removeResidual(s,clean,end-f->aligned);
    // Speex NS delays the uplink by one block. Match on the same interval
    // after AEC but before nonlinear suppression changes the speaker timbre.
    memcpy(local,f->lastClean,sizeof(clean));
    memcpy(f->lastClean,clean,sizeof(clean));
    speex_preprocess_run(f->noise,clean);
    memcpy(p->pcm,clean,sizeof(clean));
}

// A virtual input can carry rendered sound seconds later. Search only
// rendered audio, never an unplayed reply. Correlation alone can move the
// reference for AEC, but only a verified waveform copy may silence a frame.
static bool alignedCopy(VoiceFilter *f, AudioState *s, const MicFrame *p) {
    uint64_t end=p->referenceEnd;
    uint64_t expected=f->expectedTap;
    f->expectedTap=0;
    f->aligned=0;
    double prior=f->lastPower;
    f->lastPower=0;
    for (int i=0;i<blockSamples;i++) f->lastPower+=(double)p->pcm[i]*p->pcm[i];
    if (!f->lastPower || !atomic_load(&s->written)) return false;
    int tap=0;
    bool copy=playbackCopyAt(s,p,end-f->offset,&tap,NULL);
    int distance=tap ? f->offset+tap : 0;
    if (!distance) {
        if (!expected && f->lastPower<=2*prior && f->search++%4) return false;
        // Multiple pitch periods can match. Prefer the best reference.
        double strongest=0;
        for (int lag=0;lag<=maxEchoOffset && lag+480<=end;lag+=referenceWindow-1920) {
            if (lag==f->offset) continue;
            int match=0;
            copy=playbackCopyAt(s,p,end-lag,&match,&strongest);
            if (match) distance=lag+match;
            if (copy) break;
        }
        if (!distance) return false;
    }
    // A vowel can match an unrelated voice at different pitch periods.
    // Compare source positions, not callback delay: 20 ms advances 480
    // rendered samples even when capture and render callbacks bunch up.
    uint64_t source=end-distance;
    f->expectedTap=source+480;
    if (!copy && (!expected || llabs((int64_t)source-(int64_t)expected)>2)) return false;
    int offset=MAX(0,distance-echoLead);
    if (abs(offset-f->offset)>echoLead) {
        f->offset=offset;
        f->cursor=0;
        s->delayA=0;
        speex_echo_state_reset(f->echo);
        f->realignments++;
    }
    if (!copy && distance>f->offset) f->aligned=distance-f->offset;
    return copy;
}

static void processInput(VoiceFilter *f, AudioState *s, MicFrame *p, int16_t *local) {
    bool copy=f ? alignedCopy(f,s,p) : playbackCopy(s,p);
    if (f) {
        // Use the previous block's evidence: the Speex output lags by 20 ms.
        // A 50 ms half-life bridges consonants between correlated vowels.
        // Only VAD gets the weighted signal. Uplink PCM, pre-roll and the
        // speaker matcher still receive the original AEC/NS path.
        double share=f->power ? f->independent/f->power : 1;
        f->vadGain=fmin(1,2*share*share);
        f->power=.76*f->power+f->lastPower;
        f->independent=.76*f->independent+(f->expectedTap ? 0 : f->lastPower);
        if (copy) f->copies++;
        // A virtual source can return exact digital silence while the
        // adapted canceller still predicts the previous playback path.
        filterInput(f,s,p,copy || !f->lastPower,local);
        return;
    }
    if (copy) memset(p->pcm,0,sizeof(p->pcm));
    memcpy(local,p->pcm,sizeof(p->pcm));
}

static int detectSpeech(Fvad *vad, const VoiceFilter *filter, const int16_t *pcm) {
    if (!filter || filter->vadGain>=1) return fvad_process(vad,pcm,blockSamples);
    int16_t detector[blockSamples];
    for (int i=0;i<blockSamples;i++) detector[i]=(int16_t)lrint(pcm[i]*filter->vadGain);
    return fvad_process(vad,detector,blockSamples);
}

// A Bluetooth switch to the two-way profile can stop a just-started engine.
// Verify progress on both clocks before opening the call. While the gate is
// closed the input callback counts frames but does not read microphone data.
typedef struct {
    uint64_t input, output;
    double time;
    unsigned consecutive;
} StartupProbe;

static bool progressed(StartupProbe *p, uint64_t input, uint64_t output, double time) {
    // A repeatedly resetting aggregate can still tick, at ~17% of real time.
    double elapsed=time-p->time;
    bool moving=elapsed>0 && input>=p->input+16000*.5*elapsed && output>=p->output+24000*.5*elapsed;
    p->consecutive=moving?p->consecutive+1:0;
    p->input=input;
    p->output=output;
    p->time=time;
    return p->consecutive >= 2;
}

// The two engine callbacks retain the storage, never the engine or VoiceAudio.
// Tearing down a call cannot free the state while a callback still references it.
@interface VoiceStorage : NSObject {
@public
    AudioState state;
}
@end
@implementation VoiceStorage
- (void)dealloc { if (state.vad) fvad_free(state.vad); }
@end

static BOOL defaultInput(AudioDeviceID *device, UInt32 *transport) {
    AudioObjectPropertyAddress p={kAudioHardwarePropertyDefaultInputDevice,kAudioObjectPropertyScopeGlobal,0};
    UInt32 size=sizeof(*device);
    if (AudioObjectGetPropertyData(kAudioObjectSystemObject,&p,0,NULL,&size,device)) return NO;
    p.mSelector=kAudioDevicePropertyTransportType;
    size=sizeof(*transport);
    return AudioObjectGetPropertyData(*device,&p,0,NULL,&size,transport)==noErr;
}

@implementation VoiceAudio {
    VoiceStorage *_storage;
    AVAudioEngine *_engine;
    AudioQueueRef _virtualMic;
    VoiceFilter _filter;
    AVSpeechSynthesizer *_localSpeech;
    void (^_nameReply)(NSData *);
    AudioState *_audio;
    uint64_t _lastRendered;
    BOOL _active;
    StartupProbe _startup;
}

- (instancetype)init {
    if ((self = [super init])) {
        _storage = [VoiceStorage new];
        _audio = &_storage->state;
        if (!(_audio->vad = fvad_new())) return nil;
        [self flush];
    }
    return self;
}

// The virtual driver's timestamp resets can stall both directions of a
// VoiceProcessingIO aggregate. Pin an input-only queue to the chosen device.
- (BOOL)prepareVirtualInput:(AudioDeviceID)device {
    AudioObjectPropertyAddress p={kAudioDevicePropertyDeviceUID,kAudioObjectPropertyScopeGlobal,0};
    CFStringRef uid=NULL;
    UInt32 size=sizeof(uid);
    if (AudioObjectGetPropertyData(device,&p,0,NULL,&size,&uid) || !uid) return NO;
    AudioStreamBasicDescription format={16000,kAudioFormatLinearPCM,kAudioFormatFlagsNativeFloatPacked,
                                        sizeof(float),1,sizeof(float),1,32,0};
    VoiceStorage *storage=_storage;
    dispatch_queue_t queue=dispatch_queue_create("com.botinkit.voice.input",DISPATCH_QUEUE_SERIAL);
    OSStatus err=AudioQueueNewInputWithDispatchQueue(&_virtualMic,&format,0,queue,
        ^(AudioQueueRef q, AudioQueueBufferRef b, const AudioTimeStamp *ts, UInt32 count,
          const AudioStreamPacketDescription *packets) {
            AudioState *s=&storage->state;
            // A buffer queued while muted must not cross into a new generation.
            uint32_t gen=(uint32_t)(uintptr_t)b->mUserData;
            acceptInput(s,b->mAudioData,b->mAudioDataByteSize/sizeof(float),gen);
            b->mUserData=(void *)(uintptr_t)atomic_load(&s->gate);
            if (AudioQueueEnqueueBuffer(q,b,0,NULL)) atomic_store(&s->inputFailed,true);
        });
    if (!err) err=AudioQueueSetProperty(_virtualMic,kAudioQueueProperty_CurrentDevice,&uid,sizeof(uid));
    CFRelease(uid);
    if (err) return NO;
    for (int i=0;i<3;i++) {
        AudioQueueBufferRef b;
        if (AudioQueueAllocateBuffer(_virtualMic,160*sizeof(float),&b)) return NO;
        b->mUserData=NULL;
        if (AudioQueueEnqueueBuffer(_virtualMic,b,0,NULL)) return NO;
    }
    return prepareFilter(&_filter);
}

- (BOOL)virtualInput { return _virtualMic!=NULL; }

- (BOOL)prepareVoiceProcessing:(AVAudioFormat *)mic {
    AVAudioInputNode *input = _engine.inputNode;
    NSError *error = nil;
    if (![input setVoiceProcessingEnabled:YES error:&error]) return NO;
    input.voiceProcessingBypassed = NO;
    input.voiceProcessingAGCEnabled = YES;
    VoiceStorage *storage = _storage;
    AVAudioSinkNode *sink = [[AVAudioSinkNode alloc] initWithReceiverBlock:
        ^OSStatus(const AudioTimeStamp *ts, AVAudioFrameCount n, const AudioBufferList *in) {
            acceptMic(&storage->state,in->mBuffers[0].mData,n);
            return noErr;
        }];
    [_engine attachNode:sink];
    [_engine connect:input to:sink format:mic];
    return YES;
}

- (AVAudioEngine *)prepareGraph {
    atomic_store(&_audio->inputFailed,false);
    AVAudioEngine *engine = _engine = [AVAudioEngine new];
    AudioDeviceID device;
    UInt32 transport;
    if (!defaultInput(&device,&transport)) return nil;
    AVAudioFormat *mic = [[AVAudioFormat alloc] initStandardFormatWithSampleRate:16000 channels:1];
    if (transport==kAudioDeviceTransportTypeVirtual) {
        if (![self prepareVirtualInput:device]) return nil;
    } else if (![self prepareVoiceProcessing:mic]) return nil;
    VoiceStorage *storage = _storage;
    AVAudioFormat *speaker = [[AVAudioFormat alloc] initStandardFormatWithSampleRate:24000 channels:1];
    AVAudioSourceNode *source = [[AVAudioSourceNode alloc] initWithFormat:speaker renderBlock:
        ^OSStatus(BOOL *silent,const AudioTimeStamp *ts,AVAudioFrameCount n,AudioBufferList *out) {
            render(&storage->state,out->mBuffers[0].mData,n);
            *silent = NO;
            return noErr;
        }];
    [engine attachNode:source];
    [engine connect:source to:engine.mainMixerNode format:speaker];
    // VoiceProcessingIO requires matching client formats. Otherwise the
    // implicit mixer edge can follow a stereo Bluetooth device (-10875).
    // Keep the TTS source and its playback cursor at 24 kHz.
    if (!_virtualMic) {
        [engine connect:engine.mainMixerNode to:engine.outputNode format:mic];
        AVAudioFormat *near = [engine.inputNode outputFormatForBus:0];
        AVAudioFormat *far = [engine.outputNode inputFormatForBus:0];
        if (![near isEqual:mic] || ![far isEqual:mic]) return nil;
    }
    [engine prepare];
    return engine;
}

- (BOOL)start {
    @try {
        if (!_engine && ![self prepareGraph]) {
            [self stop];
            return NO;
        }
        _startup=(StartupProbe){atomic_load(&_audio->inputClock),atomic_load(&_audio->emitted),
                                NSProcessInfo.processInfo.systemUptime,0};
        NSError *error = nil;
        if (![_engine startAndReturnError:&error]) {
            os_log_error(OS_LOG_DEFAULT, "VoiceAudio start failed status=%{public}ld", (long)error.code);
            return NO;
        }
        if (_virtualMic) {
            if (!_active && AudioQueueStart(_virtualMic,NULL)) return NO;
        } else {
            AVAudioInputNode *input = _engine.inputNode;
            if (!input.isVoiceProcessingEnabled || input.isVoiceProcessingBypassed ||
                !_engine.outputNode.isVoiceProcessingEnabled ||
                [input outputFormatForBus:0].sampleRate != 16000) return NO;
        }
        _active=YES;
        return YES;
    } @catch (NSException *ignored) {
        return NO;
    }
}

- (BOOL)isRunning {
    return _active && _engine.isRunning;
}

- (BOOL)startupReady {
    return self.isRunning && !atomic_load(&_audio->inputFailed) &&
           progressed(&_startup,atomic_load(&_audio->inputClock),atomic_load(&_audio->emitted),
                      NSProcessInfo.processInfo.systemUptime);
}

- (void)capture:(BOOL)enabled generation:(uint32_t)generation {
    uint32_t old=atomic_exchange(&_audio->gate,0);
    atomic_store(&_audio->consumed,atomic_load(&_audio->produced));
    if (_virtualMic) {
        if (old) releaseFilter(&_filter);
        if (enabled && !_filter.noise && !prepareFilter(&_filter)) {
            atomic_store(&_audio->inputFailed,true);
            return;
        }
        if (!enabled) releaseFilter(&_filter);
    }
    if (enabled) {
        _audio->delayA=0;
        fvad_reset(_audio->vad);
        fvad_set_sample_rate(_audio->vad,16000);
        fvad_set_mode(_audio->vad,2);
    }
    atomic_store(&_audio->gate,enabled?generation:0);
    if (_engine && !_virtualMic) _engine.inputNode.voiceProcessingInputMuted=!enabled;
}

// Convert the whole short utterance once. The compact Chinese system
// voices may supply 22.05 kHz buffers, while the playback ring is 24 kHz.
static NSData *localPCM(NSData *data, AVAudioFormat *format) {
    if (!data.length || !format) return nil;
    AVAudioFrameCount n = (AVAudioFrameCount)(data.length / format.streamDescription->mBytesPerFrame);
    AVAudioPCMBuffer *source = [[AVAudioPCMBuffer alloc] initWithPCMFormat:format frameCapacity:n];
    if (!source) return nil;
    source.frameLength = n;
    memcpy(source.mutableAudioBufferList->mBuffers[0].mData,data.bytes,data.length);
    AVAudioFormat *out = [[AVAudioFormat alloc] initWithCommonFormat:AVAudioPCMFormatInt16 sampleRate:24000 channels:1 interleaved:YES];
    AVAudioConverter *converter = [[AVAudioConverter alloc] initFromFormat:format toFormat:out];
    AVAudioPCMBuffer *dest = [[AVAudioPCMBuffer alloc] initWithPCMFormat:out frameCapacity:15*24000];
    if (!converter || !dest) return nil;
    __block BOOL consumed = NO;
    NSError *error = nil;
    AVAudioConverterOutputStatus status = [converter convertToBuffer:dest error:&error withInputFromBlock:
        ^AVAudioBuffer *(AVAudioPacketCount packets, AVAudioConverterInputStatus *result) {
            if (consumed) { *result=AVAudioConverterInputStatus_EndOfStream; return nil; }
            consumed=YES;
            *result=AVAudioConverterInputStatus_HaveData;
            return source;
        }];
    if (status==AVAudioConverterOutputStatus_Error || error || !dest.frameLength || dest.frameLength==dest.frameCapacity) return nil;
    return [NSData dataWithBytes:dest.int16ChannelData[0] length:dest.frameLength*sizeof(int16_t)];
}

- (void)finishName:(NSData *)pcm {
    if (!_nameReply) return;
    void (^reply)(NSData *) = _nameReply;
    _nameReply = nil;
    AVSpeechSynthesizer *synth = _localSpeech;
    _localSpeech = nil;
    if (!pcm) [synth stopSpeakingAtBoundary:AVSpeechBoundaryImmediate];
    reply(pcm);
}

- (void)prepareName:(NSString *)text voice:(NSString *)voice completion:(void (^)(NSData *))completion {
    [self finishName:nil];
    NSString *identifier = [voice isEqual:@"Meijia"] ? @"com.apple.voice.compact.zh-TW.Meijia" : @"com.apple.voice.compact.zh-CN.Tingting";
    AVSpeechSynthesisVoice *local = [AVSpeechSynthesisVoice voiceWithIdentifier:identifier];
    if (!local) { completion(nil); return; }
    AVSpeechUtterance *utterance = [AVSpeechUtterance speechUtteranceWithString:text];
    utterance.voice = local;
    _nameReply = [completion copy];
    _localSpeech = [AVSpeechSynthesizer new];
    __weak AVSpeechSynthesizer *owner = _localSpeech;
    __weak VoiceAudio *weakSelf = self;
    NSMutableData *data = [NSMutableData data];
    __block AVAudioFormat *format = nil;
    // writeUtterance only produces local buffers. Never use the device's
    // independent speech output, which would bypass AEC and barge-in.
    [_localSpeech writeUtterance:utterance toBufferCallback:^(AVAudioBuffer *buffer) {
        VoiceAudio *audio = weakSelf;
        if (!audio || !owner || audio->_localSpeech != owner) return;
        AVAudioPCMBuffer *part = (AVAudioPCMBuffer *)buffer;
        if (!part.frameLength) { [audio finishName:localPCM(data,format)]; return; }
        if (!format) format = part.format;
        if (format.channelCount != 1 || ![part.format isEqual:format] ||
            format.commonFormat != AVAudioPCMFormatFloat32 ||
            data.length/sizeof(float) + part.frameLength > 15*format.sampleRate) {
            [audio finishName:nil];
            return;
        }
        [data appendBytes:part.floatChannelData[0] length:part.frameLength*sizeof(float)];
    }];
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 5*NSEC_PER_SEC),dispatch_get_main_queue(), ^{
        VoiceAudio *audio = weakSelf;
        if (audio && owner && audio->_localSpeech == owner) [audio finishName:nil];
    });
}

- (BOOL)enqueue:(NSData *)pcm {
    AudioState *s = _audio;
    uint64_t head = atomic_load(&s->written);
    NSUInteger n = pcm.length/2;
    if (n==0 || n>480 || (pcm.length&1) || head+n-atomic_load(&s->rendered)>24000) return NO;
    const int16_t *src = pcm.bytes;
    for (NSUInteger i=0;i<n;i++) {
        atomic_store_explicit(&s->play[(head+i)%capacity],src[i],memory_order_relaxed);
    }
    atomic_store(&s->written,head+n);
    return YES;
}

- (void)finish { atomic_store(&_audio->startAt,0); }

- (uint64_t)flush {
    [self finishName:nil];
    uint64_t w = atomic_load(&_audio->written);
    // A 99 ms interpacket gap drained the three-packet buffer on Mac.
    // Six 20 ms packets cover that gap. finish still releases short replies.
    atomic_store(&_audio->startAt,w+6*480);
    uint64_t consumed=atomic_exchange(&_audio->rendered,w)-_audio->base;
    _audio->base = _lastRendered = w;
    return consumed;
}

- (NSDictionary *)tick:(NSMutableArray<NSData *> *)speakerPCM {
    AudioState *s=_audio;
    if (!_active || !_engine.isRunning) return @{@"fault":@YES,@"cause":@"engine_stopped"};
    if (!_virtualMic && _engine.inputNode.isVoiceProcessingBypassed) return @{@"fault":@YES,@"cause":@"vp_bypass"};
    if (atomic_load(&s->inputFailed)) return @{@"fault":@YES,@"cause":@"input_queue"};
    return [self drainCaptured:speakerPCM];
}

- (NSDictionary *)drainCaptured:(NSMutableArray<NSData *> *)speakerPCM {
    AudioState *s=_audio;
    uint64_t cursor=atomic_load(&s->rendered);
    uint64_t n=atomic_load(&s->consumed);
    uint64_t end=atomic_load(&s->produced);
    uint32_t gen=atomic_load(&s->gate);
    uint32_t lost=atomic_exchange(&s->overrun,0);
    if (cursor==_lastRendered && n==end && !lost) return nil;
    _lastRendered=cursor;
    // Stale samples cannot stand in for a pause. Reopen only the input
    // generation after JS reports the discontinuity. Leave playback intact.
    if (gen && lost==gen) {
        atomic_store(&s->gate,0);
        atomic_store(&s->consumed,end);
        releaseFilter(&_filter);
        return @{@"generation":@(gen),@"gap":@YES,@"rendered":@(cursor-s->base)};
    }
    NSMutableArray *frames=[NSMutableArray array];
    uint64_t stop=MIN(end,n+maxBatch);
    while (n<stop) {
        MicFrame *p=&s->packet[n++%slots];
        if (p->generation!=gen) continue;
        int16_t local[blockSamples];
        processInput(self.virtualInput ? &_filter : NULL,s,p,local);
        int speech=detectSpeech(s->vad,self.virtualInput ? &_filter : NULL,p->pcm);
        if (speech<0) return @{@"fault":@YES,@"cause":@"vad"};
        [speakerPCM addObject:[NSData dataWithBytes:local length:sizeof(local)]];
        NSData *bytes=[NSData dataWithBytes:p->pcm length:sizeof(p->pcm)];
        [frames addObject:@{@"pcm":[bytes base64EncodedStringWithOptions:0],@"speech":@(speech==1)}];
    }
    atomic_store(&s->consumed,n);
    return @{@"frames":frames,@"pending":@(end-n),@"generation":@(gen),@"rendered":@(cursor-s->base)};
}

- (void)stop {
    [self finishName:nil];
    atomic_store(&_audio->gate,0);
    _active=NO;
    if (_virtualMic) {
        AudioQueueDispose(_virtualMic,true);
        _virtualMic=NULL;
    }
    releaseFilter(&_filter);
    [_engine stop];
    _engine=nil;
}

- (void)dealloc {
    if (_engine || _virtualMic) [self stop];
}
@end
