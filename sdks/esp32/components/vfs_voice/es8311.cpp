#include "vfs_device.hpp"
#include "audio_stream.hpp"

#include "driver/i2c_master.h"
#include "driver/i2s_std.h"
#include "esp_attr.h"
#include "esp_codec_dev.h"
#include "esp_codec_dev_defaults.h"
#include <atomic>
#include <new>

namespace vfs {

struct Es8311::Driver {
    i2c_master_bus_handle_t bus=nullptr;
    i2s_chan_handle_t rx=nullptr, tx=nullptr;
    const audio_codec_data_if_t* data=nullptr;
    const audio_codec_ctrl_if_t* control=nullptr;
    const audio_codec_gpio_if_t* gpio=nullptr;
    const audio_codec_if_t* codec=nullptr;
    esp_codec_dev_handle_t dev=nullptr;
    CaptureStream capture;
    PlaybackStream playback;
    std::atomic<uint32_t> dma{0};
    std::atomic<bool> overrun{false};

    static bool onSent(i2s_chan_handle_t, i2s_event_data_t*, void* ptr);
    static bool onOverflow(i2s_chan_handle_t, i2s_event_data_t*, void* ptr);

    bool open() {
        i2c_master_bus_config_t i2c{};
        i2c.i2c_port=I2C_NUM_0;
        i2c.sda_io_num=GPIO_NUM_15; i2c.scl_io_num=GPIO_NUM_14;
        i2c.clk_source=I2C_CLK_SRC_DEFAULT;
        i2c.glitch_ignore_cnt=7;
        i2c.flags.enable_internal_pullup=1;
        if (i2c_new_master_bus(&i2c,&bus)!=ESP_OK) return false;

        i2s_chan_config_t c=I2S_CHANNEL_DEFAULT_CONFIG(I2S_NUM_0,I2S_ROLE_MASTER);
        c.dma_desc_num=audioDmaDescriptors;
        c.dma_frame_num=audioDmaSamples;
        c.auto_clear_after_cb=true;
        if (i2s_new_channel(&c,&tx,&rx)!=ESP_OK) return false;
        i2s_std_config_t mode{};
        mode.clk_cfg=I2S_STD_CLK_DEFAULT_CONFIG(audioSampleRate);
        mode.slot_cfg=I2S_STD_PHILIPS_SLOT_DEFAULT_CONFIG(I2S_DATA_BIT_WIDTH_16BIT,I2S_SLOT_MODE_MONO);
        mode.slot_cfg.slot_mask=I2S_STD_SLOT_LEFT;
        mode.gpio_cfg.mclk=GPIO_NUM_16; mode.gpio_cfg.bclk=GPIO_NUM_9; mode.gpio_cfg.ws=GPIO_NUM_45;
        mode.gpio_cfg.din=GPIO_NUM_10; mode.gpio_cfg.dout=GPIO_NUM_8;
        if (i2s_channel_init_std_mode(tx,&mode)!=ESP_OK || i2s_channel_init_std_mode(rx,&mode)!=ESP_OK) return false;
        i2s_event_callbacks_t tx_cb{}, rx_cb{};
        tx_cb.on_sent=onSent;
        rx_cb.on_recv_q_ovf=onOverflow;
        if (i2s_channel_register_event_callback(tx,&tx_cb,this)!=ESP_OK ||
            i2s_channel_register_event_callback(rx,&rx_cb,this)!=ESP_OK ||
            i2s_channel_enable(tx)!=ESP_OK || i2s_channel_enable(rx)!=ESP_OK) return false;

        audio_codec_i2s_cfg_t io{};
        io.port=I2S_NUM_0; io.rx_handle=rx; io.tx_handle=tx;
        data=audio_codec_new_i2s_data(&io);
        audio_codec_i2c_cfg_t ctrl{};
        ctrl.port=I2C_NUM_0; ctrl.bus_handle=bus; ctrl.addr=ES8311_CODEC_DEFAULT_ADDR;
        control=audio_codec_new_i2c_ctrl(&ctrl);
        gpio=audio_codec_new_gpio();
        if (!control || !gpio || !data) return false;
        es8311_codec_cfg_t cfg{};
        cfg.ctrl_if=control; cfg.gpio_if=gpio; cfg.use_mclk=true;
        cfg.pa_pin=GPIO_NUM_46; cfg.codec_mode=ESP_CODEC_DEV_WORK_MODE_BOTH;
        codec=es8311_codec_new(&cfg);
        if (!codec) return false;
        esp_codec_dev_cfg_t d{};
        d.dev_type=ESP_CODEC_DEV_TYPE_IN_OUT; d.codec_if=codec; d.data_if=data;
        dev=esp_codec_dev_new(&d);
        esp_codec_dev_sample_info_t format{};
        format.bits_per_sample=16; format.sample_rate=audioSampleRate; format.channel=1;
        capture.setEnabled(true);
        return dev && esp_codec_dev_open(dev,&format)==ESP_CODEC_DEV_OK &&
               esp_codec_dev_set_in_gain(dev,24.0f)==ESP_CODEC_DEV_OK &&
               esp_codec_dev_set_out_vol(dev,25)==ESP_CODEC_DEV_OK;
    }

    bool microphone(Session& s,uint32_t ms) {
        const bool enabled=s.capturing();
        if (enabled!=capture.enabled()) {
            if ((enabled ? i2s_channel_enable(rx) : i2s_channel_disable(rx))!=ESP_OK) return false;
            capture.setEnabled(enabled);
            overrun.store(false);
        }
        if (!enabled) return true;
        size_t bytes=0;
        auto err=i2s_channel_read(rx,capture.writeData(),capture.writableBytes(),&bytes,0);
        if (err!=ESP_OK && err!=ESP_ERR_TIMEOUT) return false;
        if (overrun.exchange(false)) {
            capture.gap(s,ms);
            return i2s_channel_disable(rx)==ESP_OK && i2s_channel_enable(rx)==ESP_OK;
        }
        capture.commit(s,bytes,ms);
        return true;
    }

    bool speaker(Session& s,uint32_t ms) {
        if (playback.sync(s)) {
            // Remove both partially written DMA and stale software frames before restarting TX.
            int16_t zero[audioDmaDescriptors*audioDmaSamples]{};
            size_t loaded=0;
            if (i2s_channel_disable(tx)!=ESP_OK ||
                i2s_channel_preload_data(tx,zero,sizeof(zero),&loaded)!=ESP_OK ||
                loaded!=sizeof(zero) || i2s_channel_enable(tx)!=ESP_OK) return false;
        }
        playback.drain(s,dma.load(),ms);
        if (!playback.prepare(s)) return true;
        size_t bytes=0;
        auto e=i2s_channel_write(tx,playback.readData(),playback.readableBytes(),&bytes,0);
        if (e!=ESP_OK && e!=ESP_ERR_TIMEOUT) return false;
        playback.consume(bytes,dma.load());
        return true;
    }

    ~Driver() {
        if (dev) { esp_codec_dev_close(dev); esp_codec_dev_delete(dev); }
        if (codec) audio_codec_delete_codec_if(codec);
        if (control) audio_codec_delete_ctrl_if(control);
        if (gpio) audio_codec_delete_gpio_if(gpio);
        if (data) audio_codec_delete_data_if(data);
        if (tx) { i2s_channel_disable(tx); i2s_del_channel(tx); }
        if (rx) { i2s_channel_disable(rx); i2s_del_channel(rx); }
        if (bus) i2c_del_master_bus(bus);
    }
};

// Xtensa must place IRAM callback literals next to out-of-line definitions.
bool IRAM_ATTR Es8311::Driver::onSent(i2s_chan_handle_t, i2s_event_data_t*, void* ptr) {
    static_cast<Driver*>(ptr)->dma.fetch_add(1,std::memory_order_relaxed);
    return false;
}
bool IRAM_ATTR Es8311::Driver::onOverflow(i2s_chan_handle_t, i2s_event_data_t*, void* ptr) {
    static_cast<Driver*>(ptr)->overrun.store(true,std::memory_order_relaxed);
    return false;
}

bool Es8311::service(Session& s,uint32_t ms) {
    if (s.state()!=State::Active) { shutdown(); return true; }
    if (!driver_) {
        if (!s.capturing() && !s.playing()) return true;
        driver_=new (std::nothrow) Driver();
        if (!driver_ || !driver_->open()) { shutdown(); return false; }
    }
    return driver_->microphone(s,ms) && driver_->speaker(s,ms);
}
void Es8311::shutdown() { delete driver_; driver_=nullptr; }
Es8311::~Es8311() { shutdown(); }

} // namespace vfs
