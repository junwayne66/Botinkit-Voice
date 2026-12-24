#pragma once

#include "afe_pipeline.hpp"

namespace vfs::afe {

// ESP32-S3 only. One instance per capture worker. No model partition.
class EspSr final : public Backend {
public:
    EspSr() = default;
    EspSr(const EspSr&)=delete;
    EspSr& operator=(const EspSr&)=delete;
    ~EspSr() override { close(); }
    bool reset() override;
    void close() override;
    Format format() const override { return format_; }
    bool echo(const int16_t*, int16_t*) override;
    void denoise(int16_t*, int16_t*) override;
private:
    struct Engine;
    Engine* engine_=nullptr;
    Format format_{};
};

} // namespace vfs::afe
