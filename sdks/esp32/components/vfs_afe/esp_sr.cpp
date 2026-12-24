#include "esp_sr.hpp"
#include "esp_afe_aec.h"
#include "esp_ns.h"
#include <new>

namespace vfs::afe {

// Use the AFE's MR module directly. The full SR factory also links wake-word inference.
struct EspSr::Engine {
    afe_aec_handle_t* aec=afe_aec_create("MR",4,AFE_TYPE_VC,AFE_MODE_LOW_COST);
    // ESP-SR 2.4.7 on S3 asserts frame_length_ms == 10, even for ns_create.
    ns_handle_t ns=ns_create(NS_FRAME_LENGTH_MS);
    ~Engine() {
        if (ns) ns_destroy(ns);
        if (aec) afe_aec_destroy(aec);
    }
};

bool EspSr::reset() {
    close();
    engine_=new (std::nothrow) Engine;
    if (!engine_) return false;
    auto* a=engine_->aec;
    if (!engine_->ns || !a || !a->handle || !a->data || a->mode!=AEC_MODE_VOIP_LOW_COST) {
        close();
        return false;
    }
    format_={size_t(afe_aec_get_chunksize(a)),size_t(a->pcm_config.total_ch_num),
             size_t(a->pcm_config.sample_rate)};
    return true;
}

void EspSr::close() {
    delete engine_;
    engine_=nullptr;
    format_={};
}

bool EspSr::echo(const int16_t* mr, int16_t* mono) {
    return afe_aec_process(engine_->aec,mr,mono)==format_.chunk*sizeof(int16_t);
}

void EspSr::denoise(int16_t* mono, int16_t* out) {
    constexpr size_t hop=16000*NS_FRAME_LENGTH_MS/1000;
    static_assert(hop==160 && Pipeline::frame==2*hop);
    ns_process(engine_->ns,mono,out);
    ns_process(engine_->ns,mono+hop,out+hop);
}

} // namespace vfs::afe
