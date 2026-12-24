#pragma once

#include <atomic>
#include <cstdint>
#include <cstring>

namespace vfs {

// The WebSocket callback produces, and the device owner consumes.
class WsInbox {
public:
    static constexpr unsigned capacity = 8;
    static constexpr int text_limit = 4096;
    static constexpr int binary_limit = 976;

    struct Chunk {
        uint8_t opcode;
        bool fin;
        int frame_size;
        int offset;
        const char* data;
        int size;
    };

    struct Message {
        char body[text_limit + 1];
        uint16_t size;
        uint8_t opcode;
    };

    // False is a transport failure. Stop feeding chunks until reset().
    bool receive(const Chunk& chunk) {
        // The WebSocket client handles close, ping and pong.
        if (chunk.opcode >= 8 && chunk.opcode <= 10) return true;
        if (chunk.opcode > 2 || !validChunk(chunk)) return false;

        const unsigned pos = tail_.load(std::memory_order_relaxed);
        auto& message = messages_[pos % capacity];
        if (frame_.offset == 0) {
            if (!beginFrame(chunk, pos, message)) return false;
        } else if (chunk.offset != frame_.offset || chunk.frame_size != frame_.size ||
                   chunk.opcode != frame_.opcode || chunk.fin != frame_.fin) {
            return false;
        }

        if (chunk.size) {
            if (message.opcode == 1 && std::memchr(chunk.data, 0, chunk.size)) return false;
            std::memcpy(message.body + message.size, chunk.data, chunk.size);
            message.size += chunk.size;
        }

        frame_.offset += chunk.size;
        if (frame_.offset == frame_.size) {
            frame_.offset = 0;
            if (chunk.fin) {
                message.body[message.size] = '\0';
                assembling_ = false;
                tail_.store(pos + 1, std::memory_order_release);
            }
        }
        return true;
    }

    const Message* front() const {
        const unsigned pos = head_.load(std::memory_order_relaxed);
        return pos == tail_.load(std::memory_order_acquire) ? nullptr : &messages_[pos % capacity];
    }

    void pop() {
        head_.store(head_.load(std::memory_order_relaxed) + 1, std::memory_order_release);
    }

    // Call after joining the WebSocket task, with no message still in use.
    void reset() {
        head_ = 0;
        tail_ = 0;
        frame_ = {};
        assembling_ = false;
    }

private:
    static bool validChunk(const Chunk& chunk) {
        return chunk.offset >= 0 && chunk.frame_size >= chunk.offset &&
               chunk.size >= 0 && chunk.size <= chunk.frame_size - chunk.offset &&
               (chunk.size ? chunk.data != nullptr : chunk.frame_size == 0);
    }

    bool beginFrame(const Chunk& chunk, unsigned pos, Message& message) {
        if (chunk.offset != 0 || (chunk.opcode == 0) != assembling_) return false;
        if (!assembling_) {
            if (pos - head_.load(std::memory_order_acquire) >= capacity) return false;
            message.opcode = chunk.opcode;
            message.size = 0;
        }

        const int limit = message.opcode == 1 ? text_limit : binary_limit;
        if (chunk.frame_size > limit - message.size ||
            (chunk.fin && chunk.frame_size == 0 && message.size == 0)) return false;

        // Each frame has its own offset. The message size spans all continuation frames.
        frame_ = {chunk.frame_size, 0, chunk.opcode, chunk.fin};
        assembling_ = true;
        return true;
    }

    Message messages_[capacity];
    std::atomic<unsigned> head_{0}, tail_{0};
    struct Frame {
        int size;
        int offset;
        uint8_t opcode;
        bool fin;
    } frame_{};
    bool assembling_ = false;
};

} // namespace vfs
