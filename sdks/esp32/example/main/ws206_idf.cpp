#include "ws206_idf.hpp"
#include "driver/i2s_tdm.h"
#include "esp_flash.h"
#include "esp_attr.h"
#include <atomic>

#if VFS_WATCH16
#include "ws206_mount.hpp"
#include "esp_timer.h"
#else
extern "C" const voice_board::Mount206* vfs_verified_ws206_v1() __attribute__((weak));
#endif

namespace voice_board {
namespace {
#if VFS_WATCH16
// A single capture owner. The first DMA EOF is published before the IDF queues
// that descriptor. Timestamping at read() would include the WSS scheduling lag.
std::atomic<bool> anchored{false};
uint64_t firstUs=0;
bool IRAM_ATTR onInput(i2s_chan_handle_t,i2s_event_data_t* data,void*) {
    if (!anchored.load(std::memory_order_relaxed) &&
        data->size==sizeof(Bus206::Input)*Bus206::block) {
        firstUs=esp_timer_get_time()-1000000ULL*Bus206::block/Bus206::rate;
        anchored.store(true,std::memory_order_release);
    }
    return false;
}
#endif
class IdfBus final : public Bus206 {
public:
    explicit IdfBus(const Mount206& board) : board_(board) {}
    bool callKeyPressed() const override { return board_.callKeyPressed(); }

    bool capture(bool enable) override {
        if (!tx_ && !open()) {
            shutdown();
            return false;
        }
        if (enable==capturing_) return true;
        overflow_=false;
#if VFS_WATCH16
        if (enable) {
            anchored=false;
            if (!captureAdc206(true)) return false;
        }
#endif
        if ((enable ? i2s_channel_enable(rx_) : i2s_channel_disable(rx_))!=ESP_OK) return false;
        capturing_=enable;
#if VFS_WATCH16
        if (!enable) return captureAdc206(false);
#endif
        return true;
    }

    int read(Input* dst, size_t count) override {
        size_t bytes=0;
        auto err=i2s_channel_read(rx_,dst,count*sizeof(Input),&bytes,0);
        if ((err!=ESP_OK && err!=ESP_ERR_TIMEOUT) || bytes%sizeof(Input)) return -2;
        if (overflow_.exchange(false)) return -1;
        return int(bytes/sizeof(Input));
    }

    int write(const Output* src, size_t count) override {
#if VFS_WATCH16
        if (flushing_ && completedBlocks()-stopAt_<descriptors+1) return 0;
#endif
        size_t bytes=0;
        auto err=i2s_channel_write(tx_,src,count*sizeof(Output),&bytes,0);
        if ((err!=ESP_OK && err!=ESP_ERR_TIMEOUT) || bytes%sizeof(Output)) return -1;
#if VFS_WATCH16
        if (bytes && !audible_) {
            if (!amplifier206(true)) return -1;
            audible_=true;
            flushing_=false;
        }
#endif
        return int(bytes/sizeof(Output));
    }

    uint32_t completedBlocks() const override { return completed_.load(); }

    bool flushOutput() override {
#if VFS_WATCH16
        // TX supplies BCLK/WS to RX. Silence at PA now and keep that master
        // clock running through a full auto-cleared DMA ring plus one block.
        if (!amplifier206(false)) return false;
        audible_=false;
        flushing_=true;
        stopAt_=completedBlocks();
        return true;
#else
        if (i2s_channel_disable(tx_)!=ESP_OK) return false;
        sending_=false;
        static constexpr Output silence[block*descriptors]{};
        size_t loaded=0;
        if (i2s_channel_preload_data(tx_,silence,sizeof(silence),&loaded)!=ESP_OK ||
            loaded!=sizeof(silence) || i2s_channel_enable(tx_)!=ESP_OK) return false;
        sending_=true;
        return true;
#endif
    }

    void shutdown() override {
        if (capturing_) i2s_channel_disable(rx_);
        if (codecs_) board_.stopCodecs();
        if (sending_) i2s_channel_disable(tx_);
        if (rx_) i2s_del_channel(rx_);
        if (tx_) i2s_del_channel(tx_);
        rx_=tx_=nullptr;
        capturing_=sending_=codecs_=false;
#if VFS_WATCH16
        audible_=flushing_=false;
#endif
    }

private:
    const Mount206& board_;
    i2s_chan_handle_t tx_=nullptr, rx_=nullptr;
    bool capturing_=false, sending_=false, codecs_=false;
#if VFS_WATCH16
    uint32_t stopAt_=0;
    bool audible_=false, flushing_=false;
#endif
    std::atomic<uint32_t> completed_{0};
    std::atomic<bool> overflow_{false};
    static bool sent(i2s_chan_handle_t,i2s_event_data_t*,void*);
    static bool overrun(i2s_chan_handle_t,i2s_event_data_t*,void*);

    bool open() {
        i2s_chan_config_t pair=I2S_CHANNEL_DEFAULT_CONFIG(I2S_NUM_AUTO,I2S_ROLE_MASTER);
        pair.dma_desc_num=descriptors;
        pair.dma_frame_num=block;
        pair.auto_clear_after_cb=true;
        if (i2s_new_channel(&pair,&tx_,&rx_)!=ESP_OK) return false;

        // Waveshare V1.0 factory bsp_audio_init_voice_24k. No 1.8 pin fallback.
        i2s_std_config_t out{};
        out.clk_cfg=I2S_STD_CLK_DEFAULT_CONFIG(rate);
        out.clk_cfg.mclk_multiple=I2S_MCLK_MULTIPLE_256;
        out.slot_cfg=I2S_STD_PHILIPS_SLOT_DEFAULT_CONFIG(I2S_DATA_BIT_WIDTH_16BIT,I2S_SLOT_MODE_STEREO);
#if VFS_WATCH16
        // esp_codec_dev 1.6.2 normally widens TX slots on opening four-channel RX.
        // We own DMA directly. Keep PCM16 but supply the same 64 clocks per frame.
        out.slot_cfg.slot_bit_width=I2S_SLOT_BIT_WIDTH_32BIT;
        out.slot_cfg.ws_width=32;
#endif
        out.gpio_cfg.mclk=GPIO_NUM_16; out.gpio_cfg.bclk=GPIO_NUM_41; out.gpio_cfg.ws=GPIO_NUM_45;
        out.gpio_cfg.dout=GPIO_NUM_40; out.gpio_cfg.din=I2S_GPIO_UNUSED;
        i2s_tdm_config_t in{};
        // IDF 6.1 full_duplex_slave derives MCLK/BCLK = 256/(4*16) = 4.
        // clk_cfg.bclk_div applies only to an external slave.
        in.clk_cfg=I2S_TDM_CLK_DEFAULT_CONFIG(rate);
        in.clk_cfg.mclk_multiple=I2S_MCLK_MULTIPLE_256;
        in.slot_cfg=I2S_TDM_PHILIPS_SLOT_DEFAULT_CONFIG(I2S_DATA_BIT_WIDTH_16BIT,I2S_SLOT_MODE_STEREO,
            static_cast<i2s_tdm_slot_mask_t>(I2S_TDM_SLOT0 | I2S_TDM_SLOT1 | I2S_TDM_SLOT2 | I2S_TDM_SLOT3));
        in.slot_cfg.total_slot=4;
#if VFS_WATCH16
        in.slot_cfg.left_align=true; // Same alignment as esp_codec_dev's TDM setup.
        in.slot_cfg.ws_width=32;
#endif
        in.gpio_cfg.mclk=out.gpio_cfg.mclk; in.gpio_cfg.bclk=out.gpio_cfg.bclk; in.gpio_cfg.ws=out.gpio_cfg.ws;
        in.gpio_cfg.dout=I2S_GPIO_UNUSED; in.gpio_cfg.din=GPIO_NUM_42;
        if (i2s_channel_init_std_mode(tx_,&out)!=ESP_OK || i2s_channel_init_tdm_mode(rx_,&in)!=ESP_OK)
            return false;
        i2s_event_callbacks_t txcb{},rxcb{};
        txcb.on_sent=sent;
        rxcb.on_recv_q_ovf=overrun;
#if VFS_WATCH16
        rxcb.on_recv=onInput;
#endif
        if (i2s_channel_register_event_callback(tx_,&txcb,this)!=ESP_OK ||
            i2s_channel_register_event_callback(rx_,&rxcb,this)!=ESP_OK ||
            i2s_channel_enable(tx_)!=ESP_OK) return false;
        sending_=true;
        codecs_=true;
        return board_.startCodecs(tx_,rx_);
    }
};

bool IRAM_ATTR IdfBus::sent(i2s_chan_handle_t,i2s_event_data_t*,void* ptr) {
    static_cast<IdfBus*>(ptr)->completed_.fetch_add(1,std::memory_order_relaxed);
    return false;
}
bool IRAM_ATTR IdfBus::overrun(i2s_chan_handle_t,i2s_event_data_t*,void* ptr) {
    static_cast<IdfBus*>(ptr)->overflow_.store(true,std::memory_order_relaxed);
    return false;
}
} // namespace

#if VFS_WATCH16
bool firstFrame206(uint64_t& us) {
    if (!anchored.load(std::memory_order_acquire)) return false;
    us=firstUs;
    return true;
}
Bus206* watch16Bus(const Mount206& owner) {
    static IdfBus bus(owner);
    return &bus;
}
#else
Bus206* idfBus206() {
    uint32_t flash=0;
    if (!vfs_verified_ws206_v1 || esp_flash_get_physical_size(nullptr,&flash)!=ESP_OK ||
        flash!=32U*1024*1024) return nullptr;
    auto* owner=vfs_verified_ws206_v1();
    if (!owner || !owner->callKeyPressed || !owner->startCodecs || !owner->stopCodecs) return nullptr;
    static IdfBus bus(*owner);
    return &bus;
}
#endif
} // namespace voice_board
