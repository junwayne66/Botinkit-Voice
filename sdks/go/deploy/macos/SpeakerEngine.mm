#import "SpeakerEngine.h"
#include "c-api.h"
#include "onnxruntime_cxx_api.h"
#include <algorithm>
#include <array>
#include <vector>

static std::vector<float> samples(NSData *pcm) {
    auto src = static_cast<const int16_t *>(pcm.bytes);
    std::vector<float> values(pcm.length / 2);
    std::transform(src, src + values.size(), values.begin(), [](int16_t x) { return x / 32768.0f; });
    return values;
}

// The extractor and segmentation graph only run on the local model actor.
@implementation SpeakerEngine {
    const SherpaOnnxSpeakerEmbeddingExtractor *_extractor;
    Ort::Env _env;
    std::unique_ptr<Ort::Session> _model;
    std::string _input, _output;
}
- (instancetype)initWithDirectory:(NSString *)directory {
    if (!(self = [super init])) return nil;
    NSString *camp = [directory stringByAppendingPathComponent:@"camp.onnx"];
    NSString *seg = [directory stringByAppendingPathComponent:@"segment.onnx"];
    for (NSString *file in @[camp, seg]) {
        if (![NSFileManager.defaultManager isReadableFileAtPath:file]) return nil;
    }
    try {
        _env = Ort::Env(ORT_LOGGING_LEVEL_ERROR,"local-segments");
        Ort::SessionOptions options;
        options.SetIntraOpNumThreads(1).SetInterOpNumThreads(1);
        options.AddConfigEntry("session.intra_op.allow_spinning", "0");
        _model = std::make_unique<Ort::Session>(_env,seg.fileSystemRepresentation,options);
        Ort::AllocatorWithDefaultOptions alloc;
        _input = _model->GetInputNameAllocated(0,alloc).get();
        _output = _model->GetOutputNameAllocated(0,alloc).get();
        SherpaOnnxSpeakerEmbeddingExtractorConfig config = {};
        config.model = camp.fileSystemRepresentation;
        config.num_threads = 1;
        config.provider = "cpu";
        _extractor = SherpaOnnxCreateSpeakerEmbeddingExtractor(&config);
        if (!_extractor) return nil;
    } catch (const std::exception &) { return nil; }
    return self;
}
- (void)dealloc {
    if (_extractor) SherpaOnnxDestroySpeakerEmbeddingExtractor(_extractor);
}
- (NSData *)activity:(NSData *)pcm {
    try {
        auto buffer = samples(pcm);
        auto mem = Ort::MemoryInfo::CreateCpu(OrtArenaAllocator, OrtMemTypeDefault);
        const int64_t dims[] = {1,1,static_cast<int64_t>(buffer.size())};
        auto in = Ort::Value::CreateTensor<float>(mem,buffer.data(),buffer.size(),dims,3);
        const char *input = _input.c_str(), *output = _output.c_str();
        auto scores = _model->Run(Ort::RunOptions{nullptr}, &input, &in, 1, &output, 1);
        auto shape = scores[0].GetTensorTypeAndShapeInfo().GetShape();
        if (shape.size() != 3 || shape[0] != 1 || shape[2] != 7) return nil;
        // pyannote 3.0 powerset: silence, 3 singleton speakers, 3 overlapping
        // pairs. Class indices are local to a chunk, never identities.
        auto p = scores[0].GetTensorData<float>();
        auto data = [NSMutableData dataWithLength:shape[1]];
        auto labels = static_cast<uint8_t *>(data.mutableBytes);
        for (int64_t i = 0; i < shape[1]; i++, p += 7)
            labels[i] = static_cast<uint8_t>(std::max_element(p, p+7) - p);
        return data;
    } catch (const std::exception &) { return nil; }
}
- (SpeakerRegion)region:(NSData *)pcm {
    auto activity = [self activity:pcm];
    if (!activity) return SpeakerRegion{-1, {}};
    auto labels = static_cast<const uint8_t *>(activity.bytes);
    const int64_t n = activity.length;
    std::array<int, 5> frames = {};
    int64_t first = n, last = 0;
    for (int64_t i = 0; i < n; i++) {
        const auto cls = labels[i];
        frames[std::min<ptrdiff_t>(4,cls)]++;
        if (cls != 0) {
            first = std::min(first, i);
            last = i;
        }
    }
    std::sort(frames.begin()+1,frames.begin()+4);
    if (frames[4] >= 14 || frames[2] >= 17) return SpeakerRegion{2, {}};
    if (frames[3] < 26) return SpeakerRegion{0, {}};
    // The pinned graph advances 270 samples. Leave 120 ms around all
    // detected speech. The range applies only to the local embedding.
    constexpr int64_t step = 270, pad = 1920;
    auto begin = std::max<int64_t>(0, first * step - pad);
    auto end = std::min<int64_t>(pcm.length/2, (last+1) * step + pad);
    auto range = NSMakeRange(2*begin, 2*(end-begin));
    return SpeakerRegion{frames[3]*4 >= n ? 1 : 0, range};
}
- (NSArray<NSNumber *> *)embedding:(NSData *)pcm {
    auto buffer = samples(pcm);
    const auto stream = SherpaOnnxSpeakerEmbeddingExtractorCreateStream(_extractor);
    if (!stream) return nil;
    SherpaOnnxOnlineStreamAcceptWaveform(stream,16000,buffer.data(),(int32_t)buffer.size());
    SherpaOnnxOnlineStreamInputFinished(stream);
    NSMutableArray<NSNumber *> *result = nil;
    if (SherpaOnnxSpeakerEmbeddingExtractorIsReady(_extractor,stream)) {
        const auto v = SherpaOnnxSpeakerEmbeddingExtractorComputeEmbedding(_extractor,stream);
        if (v) {
            int n = SherpaOnnxSpeakerEmbeddingExtractorDim(_extractor);
            result = [NSMutableArray arrayWithCapacity:n];
            for (int i=0; i<n; i++) [result addObject:@(v[i])];
            SherpaOnnxSpeakerEmbeddingExtractorDestroyEmbedding(v);
        }
    }
    SherpaOnnxDestroyOnlineStream(stream);
    return result;
}
@end
