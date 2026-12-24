#import <Foundation/Foundation.h>
#import "SpeakerEngine.h"

NS_ASSUME_NONNULL_BEGIN
@interface VoiceAudio : NSObject
- (BOOL)start;
@property (nonatomic, readonly, getter=isRunning) BOOL running;
@property (nonatomic, readonly) BOOL virtualInput;
- (BOOL)startupReady;
- (void)stop;
- (void)capture:(BOOL)enabled generation:(uint32_t)generation;
- (void)prepareName:(NSString *)text voice:(NSString *)voice completion:(void (^)(NSData * _Nullable))completion;
- (BOOL)enqueue:(NSData *)pcm;
- (uint64_t)flush;
- (void)finish;
// Speaker samples remain in the native host, outside the transport payload.
- (nullable NSDictionary *)tick:(NSMutableArray<NSData *> *)speakerPCM;
@end
NS_ASSUME_NONNULL_END
