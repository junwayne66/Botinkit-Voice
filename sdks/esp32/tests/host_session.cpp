#include "vfs_session.hpp"

#include <charconv>
#include <cstring>
#include <iostream>
#include <sstream>
#include <string>

namespace {
constexpr size_t textLimit = 4096;
constexpr size_t audioLimit = 976;
constexpr size_t captureSamples = 320;

int nibble(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

bool decodeHex(const std::string& hex, uint8_t* bytes, size_t size) {
    for (size_t i = 0; i < size; ++i) {
        const int hi = nibble(hex[2 * i]);
        const int lo = nibble(hex[2 * i + 1]);
        if (hi < 0 || lo < 0) return false;
        bytes[i] = static_cast<uint8_t>((hi << 4) | lo);
    }
    return true;
}

void printHex(const uint8_t* bytes, size_t size) {
    constexpr char digits[] = "0123456789abcdef";
    for (size_t i = 0; i < size; ++i) {
        std::cout.put(digits[bytes[i] >> 4]);
        std::cout.put(digits[bytes[i] & 15]);
    }
    std::cout.put('\n');
}

void step(vfs::Session& session, uint32_t ms) {
    vfs::Speaker frame;
    if (session.speaker(frame)) {
        uint8_t bytes[sizeof frame.pcm];
        for (size_t i = 0; i < frame.n; ++i) {
            const auto bits = static_cast<uint16_t>(frame.pcm[i]);
            bytes[2 * i] = static_cast<uint8_t>(bits);
            bytes[2 * i + 1] = static_cast<uint8_t>(bits >> 8);
        }
        std::cout << "play " << frame.epoch << ' ';
        printHex(bytes, 2 * frame.n);
        session.drained(frame.epoch, frame.n, ms);
    }
    session.tick(ms);
}

bool feed(vfs::Session& session, uint32_t ms, const std::string& op, const std::string& hex) {
    const size_t size = hex.size() / 2;
    if (hex.size() % 2 || size > textLimit) return false;
    if ((op == "audio" || op == "reject-audio") && size > audioLimit) return false;
    if (op == "pcm" && size != 2 * captureSamples) return false;

    uint8_t bytes[textLimit + 1];
    if (!decodeHex(hex, bytes, size)) return false;
    if (op == "reject-audio") return !session.audio(bytes, size, ms);
    if (op == "audio") return session.audio(bytes, size, ms);
    if (op == "text") {
        if (std::memchr(bytes, 0, size)) return false;
        bytes[size] = 0;
        return session.text(reinterpret_cast<const char*>(bytes), ms);
    }

    int16_t samples[captureSamples];
    for (size_t i = 0; i < captureSamples; ++i) {
        const int bits = bytes[2 * i] | (bytes[2 * i + 1] << 8);
        samples[i] = static_cast<int16_t>(bits < 0x8000 ? bits : bits - 0x10000);
    }
    session.capture(samples, ms);
    return true;
}

bool run(vfs::Session& session, const std::string& line) {
    std::istringstream command(line);
    std::string time, op, hex, extra;
    if (!(command >> time >> op)) return false;
    uint32_t ms;
    const auto end = time.data() + time.size();
    const auto parsed = std::from_chars(time.data(), end, ms);
    if (parsed.ec != std::errc{} || parsed.ptr != end) return false;

    if (op == "text" || op == "audio" || op == "reject-audio" || op == "pcm") {
        return (command >> hex) && !(command >> extra) && feed(session, ms, op, hex);
    }
    if (command >> extra) return false;
    if (op == "open") return session.connected("vfs.v1", "demo", ms);
    if (op == "step") step(session, ms);
    else if (op == "tick") session.tick(ms);
    else if (op == "lost") session.lost(ms);
    else if (op == "bye") session.hangup(ms);
    else return false;
    return true;
}
} // namespace

int main(int argc, char** argv) {
    const bool observeCaptions = argc == 2 && std::strcmp(argv[1], "--captions") == 0;
    vfs::Captions captions;
    vfs::Session session(observeCaptions ? &captions : nullptr);
    std::string captionTurn;
    int captionRevision = -1;
    bool captionFinal = false;
    char line[2 * textLimit + 32];
    while (std::cin.getline(line, sizeof line)) {
        const auto length = std::cin.gcount() - !std::cin.eof();
        if (!run(session, std::string(line, length))) {
            std::cout << "err" << std::endl;
            return 1;
        }
        vfs::Packet packet;
        while (session.next(packet)) {
            std::cout << (packet.binary ? "audio " : "text ");
            printHex(packet.bytes, packet.size);
        }
        // The screen change counter also includes updates unrelated to input captions.
        if (observeCaptions && (captionTurn != captions.turn || captionRevision != captions.revision ||
                                captionFinal != captions.final)) {
            captionTurn = captions.turn;
            captionRevision = captions.revision;
            captionFinal = captions.final;
            if (!captionTurn.empty()) {
                std::cout << "caption " << int(captionFinal) << ' ' << captionTurn << ' ' << captionRevision << ' ';
                printHex(reinterpret_cast<const uint8_t*>(captions.input), std::strlen(captions.input));
            }
        }
        std::cout << "ok " << session.flushSerial() << ' ' << int(session.capturing()) << std::endl;
    }
    if (std::cin.bad() || !std::cin.eof()) {
        std::cout << "err" << std::endl;
        return 1;
    }
    return 0;
}
