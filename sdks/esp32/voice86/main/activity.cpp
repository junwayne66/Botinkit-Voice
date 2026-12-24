#include "activity.hpp"
#include "model_path.h"
#include "esp_timer.h"
#include "esp_heap_caps.h"
#include "miniz.h"
#include <cstring>
#include <new>

namespace voice86 {
extern "C" const uint8_t voice86_models[], voice86_models_end[];

// The verified, compressed blob is inside the app. Both ESP-SR handles
// retain pointers to the same aligned, device-lifetime PSRAM allocation.
static srmodel_list_t* unpackModels() {
    uint32_t bytes;
    std::memcpy(&bytes,voice86_models,sizeof(bytes));
    auto* data=static_cast<uint8_t*>(heap_caps_aligned_alloc(16,bytes,MALLOC_CAP_SPIRAM|MALLOC_CAP_8BIT));
    auto* dec=static_cast<tinfl_decompressor*>(heap_caps_malloc(sizeof(tinfl_decompressor),MALLOC_CAP_SPIRAM|MALLOC_CAP_8BIT));
    if (!data || !dec) { heap_caps_free(dec); heap_caps_free(data); return nullptr; }
    tinfl_init(dec);
    const size_t compressed=uintptr_t(voice86_models_end)-uintptr_t(voice86_models)-sizeof(bytes);
    size_t in=compressed,out=bytes;
    const auto status=tinfl_decompress(dec,voice86_models+sizeof(bytes),&in,data,data,&out,
        TINFL_FLAG_PARSE_ZLIB_HEADER|TINFL_FLAG_USING_NON_WRAPPING_OUTPUT_BUF);
    heap_caps_free(dec);
    if (status!=TINFL_STATUS_DONE || out!=bytes || in!=compressed) {
        heap_caps_free(data);
        return nullptr;
    }
    return srmodel_load(data);
}

bool Activity::loadCommands(char* name) {
    mnReady_=-1;
    mn_=esp_mn_handle_from_name(name);
    if (!mn_) return false;
    mnReady_=-2;
    commands_=mn_->create(name,5000);
    if (!commands_) return false;
    mnReady_=-3;
    mnHop_=unsigned(mn_->get_samp_chunksize(commands_));
    if (mn_->get_samp_rate(commands_)!=16000) return false;
    auto* memory=heap_caps_aligned_alloc(16,sizeof(Recognizer),MALLOC_CAP_SPIRAM|MALLOC_CAP_8BIT);
    if (!memory) return false;
    input_=new(memory) Recognizer();
    if (!input_->frames.reset(mnHop_)) return false;
    static char text[][32]={"she bei","tiao da yin liang","tiao xiao yin liang","cha xun dian liang"};
    static esp_mn_phrase_t phrases[4]{};
    static esp_mn_node_t nodes[5]{};
    mnReady_=-4;
    for (int i=0;i<4;i++) {
        phrases[i].string=text[i];
        phrases[i].command_id=i+1;
        nodes[i+1].phrase=&phrases[i];
        nodes[i].next=&nodes[i+1];
    }
    auto* rejected=mn_->set_speech_commands(commands_,nodes);
    if (!rejected || rejected->num) return false;
    mn_->clean(commands_);
    mnReady_=1;
    return true;
}

Command Activity::recognize(int16_t* pcm) {
    if (mnReady_!=1) return Command::None;
    const auto start=esp_timer_get_time();
    const auto state=mn_->detect(commands_,pcm);
    const auto elapsed=unsigned(esp_timer_get_time()-start);
    if (elapsed>mnPeak_) mnPeak_=elapsed;
    ++mnFrames_;
    if (state==ESP_MN_STATE_DETECTING) return Command::None;
    Command cmd=Command::None;
    if (state==ESP_MN_STATE_DETECTED) {
        const auto* r=mn_->get_results(commands_);
        if (r && r->num>0 && r->command_id[0]>=1 && r->command_id[0]<=4)
            cmd=Command(r->command_id[0]);
    }
    mn_->clean(commands_);
    return cmd;
}

bool Activity::prepare() {
    auto* slots=heap_caps_aligned_alloc(16,sizeof(VadInbox::Storage),MALLOC_CAP_SPIRAM|MALLOC_CAP_8BIT);
    if (!slots) return false;
    inbox_.bind(*new(slots) VadInbox::Storage{});
    auto* list=unpackModels();
    if (!list || list->num!=2 || std::strcmp(list->model_name[0],"vadnet1_medium") ||
        std::strcmp(list->model_name[1],"mn5q8_cn")) return false;
    const auto* name=list->model_name[0];
    vad_=esp_vadn_handle_from_name(name);
    if (!vad_) return false;
    net_=vad_->create(name,VAD_MODE_1,1,96,160);
    if (!net_) return false;
    const int n=vad_->get_samp_chunksize(net_);
    if (vad_->get_samp_rate(net_)!=16000 || vad_->get_channel_num(net_)!=1 ||
        !frames_.reset(n)) return false;
    // Exercise the real inference path with silence before any mic can open.
    alignas(16) int16_t silence[1024]{};
    if (vad_->detect(net_,silence)!=VAD_SILENCE) return false;
    vad_->clean(net_);
    hop_=unsigned(n);
    loadCommands(list->model_name[1]);
    return true;
}

bool Activity::reset() {
    if (!hop_ || !frames_.reset(hop_)) return false;
    return sr_.reset();
}

void Activity::close() {
    sr_.close();
    frames_.reset(0);
    inbox_.reset();
    candidate_=Command::None;
    notify_=true;
}

bool Activity::echo(const int16_t* mr,int16_t* out) {
    const auto start=esp_timer_get_time();
    const bool ok=sr_.echo(mr,out);
    const auto elapsed=unsigned(esp_timer_get_time()-start);
    if (elapsed>aecUs_) aecUs_=elapsed;
    return ok;
}

void Activity::denoise(int16_t* mono,int16_t* out) {
    const auto start=esp_timer_get_time();
    sr_.denoise(mono,out);
    const auto elapsed=unsigned(esp_timer_get_time()-start);
    if (elapsed>nsUs_) nsUs_=elapsed;
    publish(out,vfs::afe::Pipeline::frame);
}

void Activity::publish(const int16_t* samples,unsigned n) {
    frames_.feed(samples,n,[this](const int16_t* data){
        if (const auto lost=inbox_.push(data,hop_)) {
            skipped_+=lost;
            candidate_=Command::None;
        }
        notify_=true;
    });
}

void Activity::observe() {
    VadInbox::Hop hop{};
    if (!inbox_.take(hop)) return;
    if (hop.clean) {
        vad_->clean(net_);
        if (mnReady_==1) mn_->clean(commands_);
        if (input_) { input_->audio.clear(); input_->frames.reset(mnHop_); }
        voiced_=false;
    }
    if (!hop.count) return;
    const auto start=esp_timer_get_time();
    const auto state=vad_->detect(net_,hop.samples);
    const auto us=unsigned(esp_timer_get_time()-start);
    Command cmd=Command::None;
    if (mnReady_==1) {
        const bool ended=input_->audio.push(hop.samples,hop.count,state==VAD_SPEECH,
            [&](const int16_t* pcm,unsigned count){
                input_->frames.feed(pcm,count,[&](int16_t* samples){
                    const auto current=recognize(samples);
                    if (current!=Command::None) cmd=current;
                });
            });
        if (ended) {
            mn_->clean(commands_);
            input_->frames.reset(mnHop_);
        }
    }
    inbox_.commit(hop,[&]{
        if (cmd!=Command::None) candidate_=cmd;
        if (us>peakUs_) peakUs_=us;
        ++total_;
        if (state==VAD_SPEECH) {
            ++speech_;
            if (!voiced_) ++starts_;
        }
        voiced_=state==VAD_SPEECH;
    });
}
}
