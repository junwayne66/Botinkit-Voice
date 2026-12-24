#include "ws_inbox.hpp"

#include <cassert>
#include <climits>
#include <cstdio>
#include <string>
#include <string_view>

using vfs::WsInbox;

static void expectMessage(WsInbox& inbox, uint8_t opcode, std::string_view body) {
    const auto* message = inbox.front();
    assert(message && message->opcode == opcode && message->size == body.size());
    assert(std::string_view(message->body, message->size) == body);
    assert(message->body[message->size] == '\0');
    inbox.pop();
}

static void testLongFrame() {
    WsInbox inbox;
    for (int length : {1537, 4096}) {
        std::string text(length, 'x');
        text.replace(1534, 3, "\xe5\xad\x97");
        for (int offset = 0; offset < length; offset += 1536) {
            const int size = length - offset > 1536 ? 1536 : length - offset;
            assert(!inbox.front());
            assert(inbox.receive({1, true, length, offset, text.data() + offset, size}));
        }
        expectMessage(inbox, 1, text);
        assert(!inbox.front());
    }
}

static void testContinuation() {
    WsInbox inbox;
    const std::string first(1600, 'a'), middle(400, 'b'), final(2096, 'c');
    assert(inbox.receive({1, false, 1600, 0, first.data(), 1536}));
    assert(inbox.receive({1, false, 1600, 1536, first.data() + 1536, 64}));
    assert(inbox.receive({9, true, 1, 0, "p", 1}));
    assert(!inbox.front());
    assert(inbox.receive({0, false, 400, 0, middle.data(), 400}));
    assert(inbox.receive({10, true, 0, 0, nullptr, 0}));
    assert(inbox.receive({0, true, 2096, 0, final.data(), 1536}));
    assert(!inbox.front());
    assert(inbox.receive({0, true, 2096, 1536, final.data() + 1536, 560}));
    expectMessage(inbox, 1, first + middle + final);

    assert(inbox.receive({1, false, 0, 0, nullptr, 0}));
    assert(inbox.receive({0, false, 1, 0, "x", 1}));
    assert(inbox.receive({0, false, 0, 0, nullptr, 0}));
    assert(!inbox.front());
    assert(inbox.receive({0, true, 0, 0, nullptr, 0}));
    expectMessage(inbox, 1, "x");
    assert(!inbox.front());
}

static void testLimits() {
    WsInbox inbox;
    const std::string binary(976, '\0');
    assert(inbox.receive({2, false, 800, 0, binary.data(), 800}));
    assert(inbox.receive({0, true, 176, 0, binary.data() + 800, 176}));
    expectMessage(inbox, 2, binary);
    assert(!inbox.receive({2, true, 977, 0, binary.data(), 1}));
    inbox.reset();
    assert(inbox.receive({2, false, 976, 0, binary.data(), 976}));
    assert(!inbox.receive({0, true, 1, 0, "x", 1}));
    assert(!inbox.front());

    inbox.reset();
    const std::string text(4096, 'x');
    assert(!inbox.receive({1, true, 4097, 0, text.data(), 1536}));
    inbox.reset();
    assert(inbox.receive({1, false, 4096, 0, text.data(), 1536}));
    assert(inbox.receive({1, false, 4096, 1536, text.data() + 1536, 1536}));
    assert(inbox.receive({1, false, 4096, 3072, text.data() + 3072, 1024}));
    assert(!inbox.front());
    assert(!inbox.receive({0, true, 1, 0, "y", 1}));
    assert(!inbox.front());
}

static void testInvalidChunks() {
    WsInbox inbox;
    const WsInbox::Chunk invalid_start[] = {
        {0, true, 1, 0, "x", 1},
        {3, true, 1, 0, "x", 1},
        {1, true, 2, 1, "x", 1},
        {1, true, 1, -1, "x", 1},
        {1, true, INT_MIN, 0, "x", 1},
        {1, true, INT_MAX, 0, "x", 1},
        {1, true, 1, 2, "x", 1},
        {1, true, 1, 0, "xx", 2},
        {1, true, 1, 0, "x", -1},
        {1, true, 1, 0, nullptr, 1},
        {1, true, 1, 0, nullptr, 0},
        {1, true, 0, 0, nullptr, 0},
    };
    for (const auto& invalid : invalid_start) {
        assert(!inbox.receive(invalid));
        assert(!inbox.front());
        inbox.reset();
    }

    const WsInbox::Chunk invalid_tail[] = {
        {1, true, 5, 0, "c", 1},
        {1, true, 5, 1, "c", 1},
        {1, true, 5, 3, "c", 1},
        {1, true, 6, 2, "c", 1},
        {1, false, 5, 2, "c", 1},
        {0, true, 5, 2, "c", 1},
        {1, true, 5, 2, "\0cd", 3},
    };
    for (const auto& invalid : invalid_tail) {
        assert(inbox.receive({1, true, 5, 0, "ab", 2}));
        assert(!inbox.receive(invalid));
        assert(!inbox.front());
        inbox.reset();
    }

    assert(inbox.receive({1, false, 1, 0, "x", 1}));
    assert(!inbox.receive({2, true, 1, 0, "y", 1}));
    assert(!inbox.front());
    inbox.reset();
    assert(inbox.receive({1, false, 1, 0, "x", 1}));
    assert(!inbox.receive({0, true, 1, 0, "\0", 1}));
    assert(!inbox.front());
}

static void testQueue() {
    WsInbox inbox;
    const char entries[] = "012345678";
    for (unsigned i = 0; i < 7; ++i)
        assert(inbox.receive({1, true, 1, 0, entries + i, 1}));
    assert(inbox.receive({1, false, 1, 0, entries + 7, 1}));
    expectMessage(inbox, 1, "0");
    assert(inbox.receive({0, true, 0, 0, nullptr, 0}));
    assert(inbox.receive({1, true, 1, 0, entries + 8, 1}));
    assert(inbox.receive({9, true, 0, 0, nullptr, 0}));
    assert(!inbox.receive({1, true, 1, 0, "x", 1}));
    for (unsigned i = 1; i < 9; ++i)
        expectMessage(inbox, 1, std::string_view(entries + i, 1));
    assert(!inbox.front());
}

static void testReset() {
    WsInbox inbox;
    assert(inbox.receive({1, true, 6, 0, "queued", 6}));
    assert(inbox.receive({1, true, 4, 0, "ol", 2}));
    inbox.reset();
    assert(!inbox.front());
    assert(!inbox.receive({1, true, 4, 2, "dd", 2}));

    inbox.reset();
    assert(inbox.receive({1, false, 3, 0, "old", 3}));
    assert(inbox.receive({8, true, 0, 0, nullptr, 0}));
    inbox.reset();
    assert(!inbox.receive({0, true, 1, 0, "!", 1}));

    inbox.reset();
    assert(inbox.receive({1, true, 3, 0, "n", 1}));
    assert(inbox.receive({1, true, 3, 1, "ew", 2}));
    expectMessage(inbox, 1, "new");
    assert(!inbox.front());
}

int main() {
    testLongFrame();
    testContinuation();
    testLimits();
    testInvalidChunks();
    testQueue();
    testReset();
    std::puts("WS inbox tests passed");
}
