// ELF link probe only. No board, credentials, pin configuration or working endpoint.
#include "vfs_device.hpp"
#ifdef TEST_ESP_SR
#include "afe_audio.hpp"
#include "esp_sr.hpp"
struct Unbound final : vfs::afe::Port {
    bool referenceVerified() const override { return false; }
    bool capture(bool) override { return false; }
    int read(vfs::afe::Block&) override { return -2; }
    int write(const uint8_t*,size_t) override { return -1; }
    uint32_t completedBlocks() const override { return 0; }
    bool flushOutput() override { return false; }
    void shutdown() override {}
};
static Unbound board;
static vfs::afe::EspSr engine;
static vfs::afe::Audio audio(board,engine);
#else
struct Unbound final : vfs::Audio {
    bool service(vfs::Session&,uint32_t) override { return false; }
    void shutdown() override {}
};
static Unbound audio;
#endif

extern "C" void app_main() {
    vfs::Device device;
#ifdef TEST_ESP_SR
    audio.process();
#endif
    if (device.begin({},audio)) device.poll();
    device.hangup();
}
