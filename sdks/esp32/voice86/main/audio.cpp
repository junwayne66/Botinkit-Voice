#include "audio.hpp"
#include "esp_timer.h"
#include <algorithm>
#include <cmath>
#include <new>

namespace voice86 {
bool AudioPort::sent(i2s_chan_handle_t, i2s_event_data_t* e, void* arg) {
    auto& p=*static_cast<AudioPort*>(arg);
    portENTER_CRITICAL_ISR(&p.mux_);
    p.bus_.sent(static_cast<int32_t*>(e->dma_buf),esp_timer_get_time());
    portEXIT_CRITICAL_ISR(&p.mux_);
    return false;
}

bool AudioPort::received(i2s_chan_handle_t, i2s_event_data_t* e, void* arg) {
    auto& p=*static_cast<AudioPort*>(arg);
    const auto us=esp_timer_get_time();
    portENTER_CRITICAL_ISR(&p.mux_);
    p.bus_.received(static_cast<const int32_t*>(e->dma_buf),us);
    portEXIT_CRITICAL_ISR(&p.mux_);
    return false;
}

bool AudioPort::start(bool duplex) {
    if (!supply_.enabled() || sleepRequested()) return false;
    i2s_chan_config_t chan=I2S_CHANNEL_DEFAULT_CONFIG(I2S_NUM_0,I2S_ROLE_MASTER);
    chan.dma_desc_num=hardwarePages;
    chan.dma_frame_num=frames;
    // The EOF callback owns the spent descriptor until it is refilled.
    chan.auto_clear_before_cb=false;
    chan.auto_clear_after_cb=false;
    if (i2s_new_channel(&chan,&tx_,duplex?&rx_:nullptr)!=ESP_OK) return false;
    i2s_std_config_t fmt{};
    fmt.clk_cfg=I2S_STD_CLK_DEFAULT_CONFIG(24000);
    fmt.slot_cfg=I2S_STD_PHILIPS_SLOT_DEFAULT_CONFIG(I2S_DATA_BIT_WIDTH_32BIT,I2S_SLOT_MODE_STEREO);
    fmt.gpio_cfg.mclk=I2S_GPIO_UNUSED;
    fmt.gpio_cfg.bclk=bclk;
    fmt.gpio_cfg.ws=ws;
    fmt.gpio_cfg.dout=speaker;
    fmt.gpio_cfg.din=duplex?mic:I2S_GPIO_UNUSED;
    i2s_event_callbacks_t cb{};
    cb.on_sent=sent;
    if (i2s_channel_init_std_mode(tx_,&fmt)!=ESP_OK ||
        i2s_channel_register_event_callback(tx_,&cb,this)!=ESP_OK) return false;
    if (rx_) {
        cb={};
        cb.on_recv=received;
        if (i2s_channel_init_std_mode(rx_,&fmt)!=ESP_OK ||
            i2s_channel_register_event_callback(rx_,&cb,this)!=ESP_OK ||
            i2s_channel_enable(rx_)!=ESP_OK) return false;
        rxOn_=true;
    }
    txOn_=i2s_channel_enable(tx_)==ESP_OK;
    return txOn_;
}

bool AudioPort::startQuiet() {
    // Only after the TX-only invitation has drained and its bus is gone.
    // This new local RX clock sends digital zeros; every delay has the same R.
    if (!start(true)) return false;
    quietRx_=true;
    return true;
}

bool AudioPort::calibrate(uint32_t ms) {
    if (!probe_) {
        peaks_={};
        micSwing_=refSwing_=0;
        probeStatus_=-1; // allocation or I2S startup
        probe_.reset(new (std::nothrow) Probe);
        if (!probe_ || !start(true)) return false;
        probeStatus_=-2; // collecting, or expired without a complete probe
        emitted_=0;
        start_=ms;
    }
    if (ms-start_>900 || !supply_.enabled() || sleepRequested()) return false;
    if (completedBlocks()<16) return true; // 80 ms of zero clocks
    if (!emitted_) {
        portENTER_CRITICAL(&mux_);
        bus_.listen(true);
        portEXIT_CRITICAL(&mux_);
    }
    if (emitted_<Probe::blocks) {
        int16_t pcm[frames];
        probe_->fill(emitted_,pcm);
        const int n=write(reinterpret_cast<const uint8_t*>(pcm),sizeof(pcm));
        if (n<0) return false;
        if (n>0) ++emitted_;
    }
    Pair pair;
    const int got=take(pair);
    if (got<0) { probeStatus_=-3; return false; }
    if (!got || !probe_->append(pair)) return true;
    capture(false);
    const bool secondPair=lag_==Probe::recheck;
    lag_=probe_->delay(peaks_);
    if (lag_==Probe::recheck) {
        // The second pair shares the original 900 ms budget and I2S clock.
        emitted_=0;
        return true;
    }
    probeStatus_=lag_<0 ? (secondPair ? -5 : -4) : (secondPair ? 2 : 1);
    probe_.reset();
    return referenceVerified();
}

bool AudioPort::capture(bool enable) {
    if (enable && (!rxOn_ || !referenceVerified() || !filter_.reset(quietRx_?0:lag_))) return false;
    portENTER_CRITICAL(&mux_);
    bus_.listen(enable);
    const bool paired=bus_.ready();
    portEXIT_CRITICAL(&mux_);
    capturing_=enable && paired;
    if (capturing_ && !readyTone_ && !quietRx_) {
        cue_.start(Action::Ready,{});
        readyTone_=true;
    }
    return !enable || paired;
}

int AudioPort::take(Pair& pair) {
    portENTER_CRITICAL(&mux_);
    const int n=bus_.take(pair);
    portEXIT_CRITICAL(&mux_);
    return n;
}

int AudioPort::read(vfs::afe::Block& block) {
    // This tone begins only once ESP-SR is ready and M/R capture is open.
    // It follows the same TX path, so the front end sees its actual reference.
    if (readyTone_ && !cue_.done(completedBlocks())) feedCue(cue_);
    if (announce_) {
        if (announcement_.done(completedBlocks())) announce_=false;
        else feedCue(announcement_);
    }
    const int ready=filter_.read(block);
    if (ready) return ready;
    Pair p;
    for (int i=0;i<4;i++) {
        const int got=take(p);
        if (got<0) { lag_=-1; return -2; } // resynchronise only on a new verified route
        if (!got) return 0;
        const auto m=std::minmax_element(p.m,p.m+frames);
        const auto r=std::minmax_element(p.r,p.r+frames);
        micSwing_=std::max(micSwing_,*m.second-*m.first);
        refSwing_=std::max(refSwing_,*r.second-*r.first);
        if (filter_.append(p)) return filter_.read(block);
    }
    return 0;
}

int AudioPort::write(const uint8_t* bytes, size_t count) {
    if (count!=2*frames) return -1;
    return submit(reinterpret_cast<const int16_t*>(bytes),media_);
}

bool AudioPort::feedCue(Prompt& cue) {
    int16_t pcm[frames];
    if (!cue.next(completedBlocks(),pcm) || submit(pcm,-1)<=0) return false;
    cue.accepted(completedBlocks());
    return true;
}

int AudioPort::submit(const int16_t* pcm,int epoch) {
    if (!txOn_ || !supply_.enabled() || sleepRequested()) return -1;
    int16_t mixed[frames];
    const bool overlay=epoch>=0 && announce_ && announcement_.next(completedBlocks(),mixed);
    if (overlay) {
        for (int i=0;i<frames;i++)
            mixed[i]=int16_t(std::clamp(int(pcm[i])/6+mixed[i],-6000,6000));
        pcm=mixed;
    }
    // Calibration stays at its measured excitation level. The echo reference
    // is read from the completed DMA buffer after gain, mixing and limiting.
    portENTER_CRITICAL(&mux_);
    const bool accepted=bus_.queue(pcm,epoch,probe_?100:volume_);
    portEXIT_CRITICAL(&mux_);
    if (accepted && overlay) announcement_.accepted(completedBlocks());
    return accepted ? 2*frames : 0;
}

uint32_t AudioPort::completedBlocks() const {
    auto* lock=&mux_;
    portENTER_CRITICAL(lock);
    const auto n=bus_.completed();
    portEXIT_CRITICAL(lock);
    return n;
}

bool AudioPort::flushOutput() {
    // Keep RX running. Up to two pages already with DMA remain in the reference.
    portENTER_CRITICAL(&mux_);
    bus_.flush();
    portEXIT_CRITICAL(&mux_);
    return true;
}

void AudioPort::progress(const vfs::Session& s,uint32_t ms) {
    received_=s.receivedAudio();
    const int epoch=s.playing() && received_.packets ? int(received_.epoch) : -1;
    portENTER_CRITICAL(&mux_);
    bus_.available(epoch,received_.samples,s.outputComplete());
    portEXIT_CRITICAL(&mux_);
    if (epoch>=0 && epoch!=media_) maxPoll_=0;
    else if (epoch>=0) maxPoll_=std::max(maxPoll_,unsigned(ms-poll_));
    media_=epoch;
    poll_=ms;
}

Render AudioPort::rendered() const {
    auto* lock=&mux_;
    portENTER_CRITICAL(lock);
    const auto value=bus_.render();
    portEXIT_CRITICAL(lock);
    return value.pages ? value : previous_;
}

void AudioPort::shutdown() {
    if (txOn_) i2s_channel_disable(tx_);
    if (rxOn_) i2s_channel_disable(rx_);
    if (txOn_) lastTx_=completedBlocks();
    if (prompting_ && promptStatus_==1) promptStatus_=3;
    if (tx_) i2s_del_channel(tx_);
    if (rx_) i2s_del_channel(rx_);
    txOn_=rxOn_=prompting_=capturing_=readyTone_=announce_=quietRx_=false;
    tx_=rx_=nullptr;
    for (auto pin:{bclk,ws,speaker}) {
        gpio_reset_pin(pin);
        gpio_set_level(pin,0);
        gpio_set_direction(pin,GPIO_MODE_INPUT_OUTPUT);
    }
    lag_=-1;
    probe_.reset();
    media_=-1;
    if (bus_.render().pages) previous_=bus_.render();
    bus_=Bus{};
    filter_=PairedConverter{};
}

#ifdef VOICE86_CUES
extern "C" const uint8_t _binary_voicebank_bin_start[];
static const uint8_t* const bank=_binary_voicebank_bin_start;
#else
static const uint8_t* const bank=nullptr;
#endif
static Clip clip(Action a,const uint8_t* bank) {
    if (!bank || (a!=Action::Offline && a!=Action::Unavailable && a!=Action::AudioError)) return {};
    const unsigned k=a==Action::Offline ? 0 : (a==Action::Unavailable ? 1 : 2);
    uint32_t offsets[2];
    std::memcpy(offsets,bank+4*k,sizeof offsets);
    return {bank+offsets[0],offsets[1]-offsets[0],true};
}

void AudioPort::say(PromptId result) {
    announcement_.speak(result,supply_.measuredMv(),bank);
    announce_=true;
}

void AudioPort::localPrompt(PromptId result) {
    prompt(Action::Ready);
    if (prompting_) cue_.speak(result,supply_.measuredMv(),bank);
}

void AudioPort::prompt(Action action) {
    // TX only. A later network change cannot turn a cue into a microphone session.
    if (!start(false)) { promptStatus_=4; shutdown(); return; }
    promptStatus_=1;
    cue_.start(action,clip(action,bank));
    start_=uint32_t(esp_timer_get_time()/1000);
    prompting_=true;
}

void AudioPort::pumpPrompt() {
    const auto done=completedBlocks();
    if (!supply_.enabled() || sleepRequested() || cue_.done(done) ||
        uint32_t(esp_timer_get_time()/1000)-start_>4500) {
        if (cue_.done(done) && supply_.enabled() && !sleepRequested()) promptStatus_=2;
        shutdown();
        return;
    }
    for (unsigned i=0;i<queuedPages && feedCue(cue_);i++) {}
}

void CallAudio::startLocal(uint32_t ms, bool unavailable) {
    local_=true;
    localStart_=ms;
    engine_.clearCommands();
    const auto id=window_.beginOffline();
    port_.localPrompt(unavailable ? PromptId::LocalUnavailable : id);
}

bool CallAudio::stepLocal(uint32_t ms) {
    if (ms-localStart_>10000) {
        shutdown();
        return true;
    }
    if (port_.prompting()) {
        port_.pumpPrompt();
        if (port_.prompting()) return true;
        if (port_.promptStatus()!=2 || !port_.startQuiet()) return false;
        window_.cueEnded(ms);
    }
    if (!audio_.local(nullptr,ms)) return false;
    const auto cmd=engine_.takeCommand();
    const auto id=window_.accept(cmd,ms);
    if (id==PromptId::None) return true;
    if (id!=PromptId::Unknown) { ++hits_; lastCmd_=cmd; }
    shutdown();
    port_.setVolume(window_.gain());
    port_.localPrompt(id);
    return true;
}

void CallAudio::processCommand(vfs::Session& s,uint32_t ms) {
    const auto cmd=engine_.takeCommand();
    if (window_.isolated() && port_.announced()) {
        if (window_.finished(ms)) {
            window_.clear();
            engine_.clearCommands();
            s.mute(false,ms); // new input epoch; local samples are never replayed
            return;
        }
        window_.cueEnded(ms);
    }
    const auto id=window_.accept(cmd,ms);
    if (id==PromptId::None) return;
    if (id==PromptId::Ready) {
        ++prefixes_;
        s.mute(true,ms);
    } else if (id!=PromptId::Unknown) {
        ++hits_;
        lastCmd_=cmd;
    }
    engine_.clearCommands();
    port_.setVolume(window_.gain());
    port_.say(id);
}

bool CallAudio::service(vfs::Session& s,uint32_t ms) {
    if (!permission_.acceptsAudio() || s.state()!=vfs::State::Active) return true;
    if (!port_.referenceVerified()) {
        if (!s.capturing()) return true;
        failed_=!port_.calibrate(ms);
    } else {
        port_.progress(s,ms);
        if (port_.capturing() && (s.capturing() || window_.isolated())) processCommand(s,ms);
        failed_=window_.isolated() ? !audio_.local(&s,ms) : !audio_.service(s,ms);
    }
    return !failed_;
}

void CallAudio::shutdown() {
    window_.clear();
    local_=false;
    engine_.clearCommands();
    audio_.shutdown();
    port_.shutdown();
}
} // namespace voice86
