#include "ws206_mount.hpp"
#include "ws206_idf.hpp"
#include "driver/gpio.h"
#include "esp_codec_dev_defaults.h"
#include "esp_log.h"

// Waveshare ESP32-S3-Touch-AMOLED-2.06 schematic V1.0 and factory BSP
// at 3de8684cc3b27a8b6aa920157ecf399287528181. No fallback pin profile.
namespace voice_board {
namespace {
constexpr char tag[]="ws206";
constexpr gpio_num_t pa=GPIO_NUM_46;
static_assert(GPIO_IS_VALID_OUTPUT_GPIO(pa));
constexpr uint8_t microphones=ES7210_SEL_MIC1 | ES7210_SEL_MIC2 | ES7210_SEL_MIC3;
i2c_master_bus_handle_t bus=nullptr;

bool powerReady(i2c_master_bus_handle_t candidate) {
    i2c_device_config_t cfg{};
    cfg.dev_addr_length=I2C_ADDR_BIT_LEN_7;
    cfg.device_address=0x34;
    cfg.scl_speed_hz=400000;
    i2c_master_dev_handle_t pmu=nullptr;
    if (i2c_master_bus_add_device(candidate,&cfg,&pmu)!=ESP_OK) return false;
    auto read=[pmu](uint8_t reg,uint8_t& value) {
        return i2c_master_transmit_receive(pmu,&reg,1,&value,1,50)==ESP_OK;
    };
    // AXP2101: ALDO1 feeds A3V3 and ALDO2 biases DSI_PWR_EN through R10.
    // Verify existing settings (500 mV + 28 x 100 mV), never sequence the
    // rails, cycle the shared bus, or change battery/charger configuration.
    uint8_t id=0, enabled=0, aldo1=0, aldo2=0;
    const bool valid=read(0x03,id) && id==0x4a && read(0x90,enabled) &&
        read(0x92,aldo1) && read(0x93,aldo2);
    const bool ok=valid && (enabled&3)==3 && (aldo1&31)==28 && (aldo2&31)==28;
    if (!valid) ESP_LOGE(tag,"AXP2101 unavailable or unsupported");
    else if (!ok) ESP_LOGE(tag,"Check PMU: EN=%02x ALDO1=%02x ALDO2=%02x",
                            enabled,aldo1,aldo2);
    return i2c_master_bus_rm_device(pmu)==ESP_OK && ok;
}

bool mount() {
    if (bus) return true;
    i2c_master_bus_config_t cfg{};
    cfg.i2c_port=I2C_NUM_0;
    cfg.sda_io_num=GPIO_NUM_15;
    cfg.scl_io_num=GPIO_NUM_14;
    cfg.clk_source=I2C_CLK_SRC_DEFAULT;
    cfg.glitch_ignore_cnt=7;
    i2c_master_bus_handle_t candidate=nullptr;
    if (i2c_new_master_bus(&cfg,&candidate)!=ESP_OK) return false;
    // ACK is a prerequisite, not proof of PCB identity. Codec defines use 8-bit addresses.
    if (!powerReady(candidate) ||
        i2c_master_probe(candidate,ES8311_CODEC_DEFAULT_ADDR>>1,50)!=ESP_OK ||
        i2c_master_probe(candidate,ES7210_CODEC_DEFAULT_ADDR>>1,50)!=ESP_OK ||
        gpio_set_level(pa,0)!=ESP_OK ||
        gpio_set_direction(pa,GPIO_MODE_OUTPUT)!=ESP_OK) {
        i2c_del_master_bus(candidate);
        return false;
    }
    bus=candidate;
    return true;
}

struct Codec {
    const audio_codec_ctrl_if_t* control=nullptr;
    const audio_codec_if_t* chip=nullptr;

    bool attach(uint8_t address) {
        audio_codec_i2c_cfg_t cfg{};
        cfg.port=I2C_NUM_0;
        cfg.bus_handle=bus;
        cfg.addr=address; // esp_codec_dev uses the shifted address.
        control=audio_codec_new_i2c_ctrl(&cfg);
        return control!=nullptr;
    }

    bool enable(uint8_t channels,uint16_t slots) {
        esp_codec_dev_sample_info_t format{};
        format.sample_rate=Bus206::rate;
        format.bits_per_sample=16;
        format.channel=channels;
        format.channel_mask=slots;
        return chip && chip->set_fs(chip,&format)==ESP_CODEC_DEV_OK &&
            chip->enable(chip,true)==ESP_CODEC_DEV_OK;
    }

    bool close() {
        bool ok=true;
        if (chip) {
            // ES8311 has separate enable and open reference counts.
            ok=chip->enable(chip,false)==ESP_CODEC_DEV_OK;
            if (audio_codec_delete_codec_if(chip)!=ESP_CODEC_DEV_OK) ok=false;
        }
        if (control && audio_codec_delete_ctrl_if(control)!=ESP_CODEC_DEV_OK) ok=false;
        chip=nullptr;
        control=nullptr;
        return ok;
    }
};
Codec speaker, input;

bool startCodecs(i2s_chan_handle_t tx,i2s_chan_handle_t rx) {
    // IdfBus owns both channels. Only configure the chips over I2C here;
    // esp_codec_dev_open would reconfigure the shared I2S clock and DMA.
    if (!tx || !rx || !speaker.attach(ES8311_CODEC_DEFAULT_ADDR)) return false;
    es8311_codec_cfg_t dac{};
    dac.ctrl_if=speaker.control;
    dac.codec_mode=ESP_CODEC_DEV_WORK_MODE_DAC;
    dac.pa_pin=-1; // Keep PA off until the DAC and its output gain are ready.
    dac.use_mclk=true;
    // V1.0 schematic U4 pin 6: VCC3V3. This is gain compensation, not rail control.
    dac.hw_gain.pa_voltage=3.3f;
    dac.hw_gain.codec_dac_voltage=3.3f;
    speaker.chip=es8311_codec_new(&dac);
    if (!speaker.enable(2,0) ||
        speaker.chip->set_vol(speaker.chip,-24.0f)!=ESP_CODEC_DEV_OK) return false;

    return true;
}

void stopCodecs() {
    const bool off=amplifier206(false);
    const bool stopped=input.close();
    if (!speaker.close() || !off || !stopped) ESP_LOGE(tag,"Codec shutdown not confirmed");
}
} // namespace

bool amplifier206(bool enabled) { return gpio_set_level(pa,enabled)==ESP_OK; }

bool captureAdc206(bool enable) {
    // Power down ADC without tearing down its control handle while TX is in use.
    if (!enable) return !input.chip || input.chip->enable(input.chip,false)==ESP_CODEC_DEV_OK;
    if (input.chip)
        return input.chip->enable(input.chip,true)==ESP_CODEC_DEV_OK &&
            input.chip->set_mic_channel_gain(input.chip,microphones,24.0f)==ESP_CODEC_DEV_OK;
    if (!input.attach(ES7210_CODEC_DEFAULT_ADDR)) return false;
    es7210_codec_cfg_t adc{};
    adc.ctrl_if=input.control;
    adc.mic_selected=microphones;
    input.chip=es7210_codec_new(&adc);
    // All four serial slots, but gain applies to physical MIC1/2/3 only.
    if (input.enable(4,0x0f) &&
        input.chip->set_mic_channel_gain(input.chip,microphones,24.0f)==ESP_CODEC_DEV_OK)
        return true;
    input.close();
    return false;
}

i2c_master_bus_handle_t controlBus206() { return bus; }

const Mount206* mountWatch16() {
    // No physical call key. Do not drive GPIO0, PMU IRQ or GPIO10.
    static const Mount206 owner{[] { return false; },startCodecs,stopCodecs};
    return mount() ? &owner : nullptr;
}
} // namespace voice_board
