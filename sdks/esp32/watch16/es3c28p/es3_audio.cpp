#include "es3_audio.hpp"
#include "es3_bus.hpp"
#include "driver/gpio.h"
#include "driver/i2s_std.h"
#include "esp_attr.h"
#include "esp_codec_dev_defaults.h"
#include "esp_timer.h"
#include <atomic>
#include <cstring>

namespace voice_board {
namespace {
constexpr gpio_num_t pa=GPIO_NUM_1;
struct Stereo { int16_t mic, dac; };
static_assert(sizeof(Stereo)==4 && sizeof(Bus206::Output)==4 && Bus206::rate==24000);

std::atomic<bool> anchored{false};
uint64_t firstUs=0;
Es3InputPath inputPath{};
bool IRAM_ATTR received(i2s_chan_handle_t,i2s_event_data_t* data,void*) {
    if (!anchored.load(std::memory_order_relaxed) &&
        data->size==Bus206::block*sizeof(Stereo)) {
        firstUs=esp_timer_get_time()-1000000ULL*Bus206::block/Bus206::rate;
        anchored.store(true,std::memory_order_release);
    }
    return false;
}

class Es3 final : public Bus206 {
public:
    bool callKeyPressed() const override { return false; }

    bool capture(bool enable) override {
        if (!tx_ && !open()) {
            shutdown();
            return false;
        }
        if (enable==listening_) return true;
        if (!enable) {
            if (i2s_channel_disable(rx_)!=ESP_OK) return false;
            listening_=false;
            anchored=false;
            std::memset(input_,0,sizeof input_);
            // ES8311 shares one power/clock domain. Mute ADC digitally, keep DAC running.
            return adcLevel(0);
        }
        anchored=false;
        overflow_=false;
        if (!adcLevel(0xbf) ||
            i2s_channel_enable(rx_)!=ESP_OK) return false;
        listening_=true;
        return true;
    }

    int read(Input* dst,size_t count) override {
        if (!listening_) return 0;
        size_t bytes=0;
        auto err=i2s_channel_read(rx_,input_,std::min(count,block)*sizeof(Stereo),&bytes,0);
        if ((err!=ESP_OK && err!=ESP_ERR_TIMEOUT) || bytes%sizeof(Stereo)) return -2;
        if (overflow_.exchange(false)) return -1;
        const size_t frames=bytes/sizeof(Stereo);
        for (size_t i=0;i<frames;++i) dst[i]={input_[i].mic,input_[i].dac,0,0};
        return int(frames);
    }

    int write(const Output* src,size_t count) override {
        if (draining_ && completedBlocks()-stopAt_<descriptors+1) return 0;
        size_t bytes=0;
        auto err=i2s_channel_write(tx_,src,count*sizeof(Output),&bytes,0);
        if ((err!=ESP_OK && err!=ESP_ERR_TIMEOUT) || bytes%sizeof(Output)) return -1;
        if (bytes && !audible_) {
            if (gpio_set_level(pa,0)!=ESP_OK) return -1;
            audible_=true;
            draining_=false;
        }
        return int(bytes/sizeof(Output));
    }

    uint32_t completedBlocks() const override { return completed_.load(); }

    bool flushOutput() override {
        // GPIO1 is active low. Let TX auto-clear a complete ring plus the current
        // descriptor while muted; stopping the I2S master would stall RX.
        if (gpio_set_level(pa,1)!=ESP_OK) return false;
        audible_=false;
        draining_=true;
        stopAt_=completedBlocks();
        return true;
    }

    void shutdown() override {
        gpio_set_level(pa,1);
        if (listening_) i2s_channel_disable(rx_);
        if (codec_) {
            codec_->enable(codec_,false);
            audio_codec_delete_codec_if(codec_);
        }
        if (control_) audio_codec_delete_ctrl_if(control_);
        if (sending_) i2s_channel_disable(tx_);
        if (rx_) i2s_del_channel(rx_);
        if (tx_) i2s_del_channel(tx_);
        tx_=rx_=nullptr;
        control_=nullptr;
        codec_=nullptr;
        listening_=sending_=audible_=draining_=false;
        anchored=false;
        std::memset(input_,0,sizeof input_);
    }

private:
    i2s_chan_handle_t tx_=nullptr,rx_=nullptr;
    const audio_codec_ctrl_if_t* control_=nullptr;
    const audio_codec_if_t* codec_=nullptr;
    Stereo input_[block]{};
    bool sending_=false,listening_=false,audible_=false,draining_=false;
    uint32_t stopAt_=0;
    std::atomic<uint32_t> completed_{0};
    std::atomic<bool> overflow_{false};

    static bool sent(i2s_chan_handle_t,i2s_event_data_t*,void*);
    static bool overflow(i2s_chan_handle_t,i2s_event_data_t*,void*);

    bool open() {
        if (gpio_set_level(pa,1)!=ESP_OK) return false;
        i2s_chan_config_t pair=I2S_CHANNEL_DEFAULT_CONFIG(I2S_NUM_0,I2S_ROLE_MASTER);
        pair.dma_desc_num=descriptors;
        pair.dma_frame_num=block;
        pair.auto_clear_after_cb=true;
        if (i2s_new_channel(&pair,&tx_,&rx_)!=ESP_OK) return false;
        i2s_std_config_t cfg{};
        cfg.clk_cfg=I2S_STD_CLK_DEFAULT_CONFIG(rate);
        cfg.clk_cfg.mclk_multiple=I2S_MCLK_MULTIPLE_256;
        cfg.slot_cfg=I2S_STD_PHILIPS_SLOT_DEFAULT_CONFIG(I2S_DATA_BIT_WIDTH_16BIT,I2S_SLOT_MODE_STEREO);
        cfg.gpio_cfg.mclk=GPIO_NUM_4;
        cfg.gpio_cfg.bclk=GPIO_NUM_5;
        cfg.gpio_cfg.ws=GPIO_NUM_7;
        cfg.gpio_cfg.dout=GPIO_NUM_8;
        cfg.gpio_cfg.din=GPIO_NUM_6;
        i2s_event_callbacks_t txcb{},rxcb{};
        txcb.on_sent=sent;
        rxcb.on_recv=received;
        rxcb.on_recv_q_ovf=overflow;
        if (i2s_channel_init_std_mode(tx_,&cfg)!=ESP_OK ||
            i2s_channel_init_std_mode(rx_,&cfg)!=ESP_OK ||
            i2s_channel_register_event_callback(tx_,&txcb,this)!=ESP_OK ||
            i2s_channel_register_event_callback(rx_,&rxcb,this)!=ESP_OK ||
            i2s_channel_enable(tx_)!=ESP_OK) return false;
        sending_=true;
        return configureCodec();
    }

    bool adcLevel(int value) {
        int actual=-1;
        return codec_->set_reg(codec_,0x17,value)==ESP_CODEC_DEV_OK &&
               codec_->get_reg(codec_,0x17,&actual)==ESP_CODEC_DEV_OK && actual==value;
    }

    bool configureCodec() {
        audio_codec_i2c_cfg_t ctrl{};
        ctrl.port=I2C_NUM_0;
        ctrl.bus_handle=es3ControlBus();
        ctrl.addr=ES8311_CODEC_DEFAULT_ADDR;
        control_=audio_codec_new_i2c_ctrl(&ctrl);
        if (!control_) return false;
        es8311_codec_cfg_t config{};
        config.ctrl_if=control_;
        config.pa_pin=-1; // The bus owner controls the active-low amplifier separately.
        config.codec_mode=ESP_CODEC_DEV_WORK_MODE_BOTH;
        config.use_mclk=true;
        config.mclk_div=256;
        config.no_dac_ref=false;
        config.hw_gain.pa_voltage=5.0f;
        config.hw_gain.codec_dac_voltage=3.3f;
        codec_=es8311_codec_new(&config);
        esp_codec_dev_sample_info_t fs{};
        fs.bits_per_sample=16;
        fs.channel=2;
        fs.sample_rate=rate;
        fs.mclk_multiple=256;
        inputPath={};
        return codec_ && codec_->set_fs(codec_,&fs)==ESP_CODEC_DEV_OK &&
            codec_->enable(codec_,true)==ESP_CODEC_DEV_OK &&
            // The driver enables a slow ADC fade. RX is off during mute changes;
            // a new near-end syllable needs full gain from the first sample.
            codec_->set_reg(codec_,0x15,0)==ESP_CODEC_DEV_OK &&
            codec_->get_reg(codec_,0x15,&inputPath.ramp)==ESP_CODEC_DEV_OK && inputPath.ramp==0 &&
            adcLevel(0) &&
            codec_->set_mic_gain(codec_,42.0f)==ESP_CODEC_DEV_OK &&
            codec_->get_reg(codec_,0x0e,&inputPath.power)==ESP_CODEC_DEV_OK &&
            codec_->get_reg(codec_,0x14,&inputPath.mic)==ESP_CODEC_DEV_OK &&
            codec_->get_reg(codec_,0x16,&inputPath.scale)==ESP_CODEC_DEV_OK &&
            codec_->get_reg(codec_,0x03,&inputPath.osr)==ESP_CODEC_DEV_OK &&
            // Analog MIC1 differential input, PGA on. set_mic_gain changes
            // digital ADC_SCALE, not the analog path or the 30 dB PGA.
            (inputPath.power&0x70)==0 && (inputPath.mic&0x7f)==0x1a && (inputPath.scale&7)==7 &&
            codec_->set_vol(codec_,-24.0f)==ESP_CODEC_DEV_OK &&
            codec_->get_reg(codec_,0x44,&inputPath.reference)==ESP_CODEC_DEV_OK && inputPath.reference==0x58;
    }
};

bool IRAM_ATTR Es3::sent(i2s_chan_handle_t,i2s_event_data_t*,void* ctx) {
    static_cast<Es3*>(ctx)->completed_.fetch_add(1,std::memory_order_relaxed);
    return false;
}
bool IRAM_ATTR Es3::overflow(i2s_chan_handle_t,i2s_event_data_t*,void* ctx) {
    static_cast<Es3*>(ctx)->overflow_.store(true,std::memory_order_relaxed);
    return false;
}
} // namespace

Es3InputPath es3InputPath() { return inputPath; }

bool es3FirstFrame(uint64_t& us) {
    if (!anchored.load(std::memory_order_acquire)) return false;
    us=firstUs;
    return true;
}

Bus206* es3AudioBus() {
    static Es3 audio;
    return es3ControlBus() ? &audio : nullptr;
}
} // namespace voice_board
