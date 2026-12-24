#include "afe_audio.hpp"

namespace vfs::afe {
using Guard=std::lock_guard<std::mutex>;

void Audio::workerFault(Error error) {
    ++metrics_.workerFailures;
    metrics_.lastWorkerFault=fault_=error;
}

void Audio::process() {
    uint32_t generation;
    Input in{};
    {
        Guard g(lock_);
        generation=requested_;
        if (generation==running_) {
            if (!generation || fault_!=Error::None) return;
            if (input_.size()) {
                auto& slot=input_.pop();
                in=slot;
                slot={};
            }
        }
    }
    if (generation!=running_) {
        pipe_.stop();
        running_=generation;
        if (!generation) return;
        const bool ok=pipe_.begin(generation,true); // requested only on a verified route
        Guard g(lock_);
        if (generation==requested_) {
            ready_=ok;
            if (!ok) workerFault(pipe_.error());
            else metrics_.chunk=pipe_.chunk();
        }
        return;
    }
    Output out{};
    auto& b=in.block;
    const bool ok=!in.count || pipe_.push(generation,b.micFirst,b.mic,b.refFirst,b.ref,in.count);
    const int got=ok ? pipe_.poll(generation,out.pcm,out.first) : -1;
    Guard g(lock_);
    if (generation!=requested_) return;
    if (got<0) workerFault(pipe_.error());
    else if (got && output_.full()) workerFault(Error::Backlog);
    else if (got) output_.push()=out;
}

bool Audio::suspend() {
    {
        Guard g(lock_);
        requested_=0;
        ready_=false;
        fault_=Error::None;
        while (input_.size()) input_.pop()={};
        while (output_.size()) output_.pop()={};
    }
    if (!listening_) return true;
    listening_=false;
    return port_.capture(false);
}

void Audio::shutdown() {
    if (!active_) return;
    suspend();
    port_.shutdown();
    speaker_=PlaybackStream{};
    active_=recovering_=false;
    if (last_==Error::None) last_=Error::Inactive;
}

bool Audio::fail(Error why) {
    last_=why;
    shutdown();
    return false;
}

// A transient overrun invalidates the draft, not the call. A failed restart
// before the first fresh frame must not spin forever or bypass the AFE.
bool Audio::gap(Session& session, uint32_t ms, Error why) {
    if (recovering_) return fail(why);
    if (!suspend()) return fail(Error::DeviceIO);
    recovering_=true;
    last_=why;
    session.captureGap(ms,why==Error::DeviceIO ? CaptureGap::Dma : CaptureGap::Processing);
    Guard g(lock_);
    ++metrics_.gaps;
    if (why==Error::Stalled) ++metrics_.stalls;
    return true;
}

bool Audio::service(Session& session, uint32_t ms) {
    if (session.state()!=State::Active) {
        shutdown();
        return true;
    }
    active_=true;
    if (!session.capturing() || epoch_!=session.inputEpoch()) {
        if (!suspend()) return fail(Error::DeviceIO);
        if (!session.capturing()) recovering_=false;
        epoch_=session.inputEpoch();
        last_=Error::Inactive;
    }
    if (!play(session,ms)) return fail(Error::DeviceIO);
    return !session.capturing() || receive(&session,ms);
}

bool Audio::local(Session* playback, uint32_t ms) {
    if (playback && (!playback->muted() || playback->state()!=State::Active)) return fail(Error::Inactive);
    active_=true;
    if (playback && !play(*playback,ms)) return fail(Error::DeviceIO);
    return receive(nullptr,ms);
}

bool Audio::receive(Session* sink, uint32_t ms) {
    auto interrupted=[&](Error why) {
        return sink ? gap(*sink,ms,why) : fail(why);
    };
    if (!port_.referenceVerified()) return fail(Error::Unverified);
    Output out{};
    bool deliver=false, ready;
    Error fault;
    {
        Guard g(lock_);
        if (!requested_) {
            if (++serial_==0) ++serial_;
            requested_=serial_;
            startMs_=ms;
        }
        ready=ready_;
        fault=fault_;
        if (output_.size()) {
            auto& slot=output_.pop();
            out=slot;
            slot={};
            deliver=true;
        }
    }
    if (fault==Error::Backlog) return interrupted(fault);
    if (fault!=Error::None) return fail(fault);
    if (!ready) return ms-startMs_<=1000 || fail(Error::Stalled);
    if (!listening_) {
        if (!port_.capture(true)) return fail(Error::DeviceIO);
        listening_=true;
        startMs_=ms;
        last_=Error::None;
    }
    Input in{};
    const int count=port_.read(in.block);
    if (count==-1) return interrupted(Error::DeviceIO);
    if (count<0 || count>int(Block::capacity)) return fail(Error::DeviceIO);
    if (count) {
        in.count=size_t(count);
        Guard g(lock_);
        if (input_.full()) {
            ++metrics_.inputOverruns;
            fault=Error::Backlog;
        }
        else input_.push()=in;
    }
    if (fault==Error::Backlog) return interrupted(fault);
    if (deliver) {
        const uint32_t firstMs=uint32_t(out.first/16);
        const int32_t age=int32_t(ms-firstMs);
        if (age<0) return fail(Error::Alignment);
        {
            Guard g(lock_);
            metrics_.maxAgeMs=std::max(metrics_.maxAgeMs,uint32_t(age));
        }
        if (age>100) return interrupted(Error::Stalled);
        if (sink) {
            port_.conditionUplink(out.pcm);
            sink->capture(out.pcm,firstMs);
        }
        recovering_=false;
        startMs_=ms;
    }
    return ms-startMs_<=100 || interrupted(Error::Stalled);
}

bool Audio::play(Session& session, uint32_t ms) {
    if (speaker_.sync(session) && !port_.flushOutput()) return false;
    speaker_.drain(session,port_.completedBlocks(),ms);
    // The owner may resume after two 5 ms DMA events. Refill before yielding
    // without waiting on a full port or delaying the next microphone read.
    for (unsigned left=port_.refillPages(); left && speaker_.prepare(session); --left) {
        const size_t bytes=std::min(speaker_.readableBytes(),audioDmaSamples*sizeof(int16_t));
        const int sent=port_.write(speaker_.readData(),bytes);
        if (sent<0 || size_t(sent)>bytes || sent%2) return false;
        if (!sent) break;
        speaker_.consume(size_t(sent),port_.completedBlocks());
        if (size_t(sent)<bytes) break;
    }
    return true;
}

} // namespace vfs::afe
