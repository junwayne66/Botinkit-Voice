#pragma once
#include "vfs_session.hpp"

namespace vfs {

// The owner retains all strings including the trust anchor through the whole call.
struct Endpoint {
    const char* uri;       // wss://host[:port]/vfs
    const char* device_id;
    const char* token;
    const char* trust_pem;
};

class Audio {
public:
    virtual ~Audio() = default;
    virtual bool service(Session& session, uint32_t ms) = 0;
    virtual void shutdown() = 0;
};

#ifdef VFS_REFERENCE_ES8311
// Waveshare ESP32-S3-Touch-AMOLED-1.8 V2. The board owner supplies power and pin ownership.
class Es8311 final : public Audio {
public:
    Es8311() = default;
    Es8311(const Es8311&) = delete;
    Es8311& operator=(const Es8311&) = delete;
    ~Es8311() override;
    bool service(Session& session, uint32_t ms) override;
    void shutdown() override;
private:
    struct Driver;
    Driver* driver_=nullptr;
};
#endif

struct WriteStats {
    uint32_t audioFrames=0, maxWriteMs=0;
    bool failed=false;
};

// Single-use call. begin/poll/buttons/destruction must run on the same owner task.
class Device {
public:
    Device() = default;
    Device(const Device&) = delete;
    Device& operator=(const Device&) = delete;
    ~Device();
    // Optional captions must outlive the call. Read them only from the owner task.
    bool begin(const Endpoint&, Audio&, Captions* captions=nullptr);
    bool poll();
    void mute(bool value);
    void cancel();
    void hangup();
    State state() const;
    bool muted() const;
    bool playing() const;
    WriteStats writeStats() const; // Async WSS writes, not server receipts.
private:
    struct Runtime;
    Runtime* runtime_=nullptr;
    WriteStats lastWrites_{};
};

} // namespace vfs
