#pragma once

#include "vfs_device.hpp"
#include <condition_variable>
#include <mutex>
#include <pthread.h>
#ifdef ESP_PLATFORM
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#endif

namespace vfs {

// Only the owner calls Session::next(). One accepted write may be in flight;
// the session remains the sole media queue and reports any capture gap.
class WsWriter {
    pthread_t thread_{};
    std::mutex mutex_;
    std::condition_variable wake_;
    Packet packet_{};
    esp_websocket_client_handle_t ws_=nullptr;
    bool pending_=false, closing_=false;
    WriteStats stats_;

    void run() {
#ifdef ESP_PLATFORM
        // Send before PCM backs up, without preempting the I2S owner (8).
        vTaskPrioritySet(nullptr,7);
#endif
        std::unique_lock<std::mutex> lock(mutex_);
        while (true) {
            wake_.wait(lock,[this]{return pending_ || closing_;});
            if (closing_) return;
            lock.unlock();
            const auto* b=reinterpret_cast<const char*>(packet_.bytes);
            const auto start=esp_timer_get_time();
            const auto wait=pdMS_TO_TICKS(1000);
            int n=packet_.binary ? esp_websocket_client_send_bin(ws_,b,packet_.size,wait)
                                 : esp_websocket_client_send_text(ws_,b,packet_.size,wait);
            const auto took=uint32_t((esp_timer_get_time()-start)/1000);
            lock.lock();
            if (took>stats_.maxWriteMs) stats_.maxWriteMs=took;
            if (packet_.binary && n==packet_.size) ++stats_.audioFrames;
            pending_=false;
            if (n!=packet_.size) {
                // Even a partial write can leave a frame on the wire. Never replay it.
                stats_.failed=true;
                return;
            }
        }
    }
public:
    bool start(esp_websocket_client_handle_t ws) {
        ws_=ws;
        closing_=pending_=false;
        stats_={};
        if (pthread_create(&thread_,nullptr,[](void* w)->void* {
            static_cast<WsWriter*>(w)->run();
            return nullptr;
        },this)==0) return true;
        ws_=nullptr;
        return false;
    }

    bool pump(Session& session) {
        std::lock_guard<std::mutex> lock(mutex_);
        if (stats_.failed) return false;
        if (!pending_ && session.next(packet_)) {
            pending_=true;
            wake_.notify_one();
        }
        return true;
    }

    WriteStats stats() {
        std::lock_guard<std::mutex> lock(mutex_);
        return stats_;
    }

    void stop() {
        if (!ws_) return;
        {
            std::lock_guard<std::mutex> lock(mutex_);
            closing_=true;
            wake_.notify_one();
        }
        pthread_join(thread_,nullptr);
        packet_={};
        ws_=nullptr;
    }
};
} // namespace vfs
