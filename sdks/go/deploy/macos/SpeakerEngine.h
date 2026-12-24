#import <Foundation/Foundation.h>
NS_ASSUME_NONNULL_BEGIN
typedef struct {
    NSInteger sources;
    NSRange activeBytes;
} SpeakerRegion;

@interface SpeakerEngine : NSObject
- (nullable instancetype)initWithDirectory:(NSString *)directory;
- (nullable NSData *)activity:(NSData *)pcm;
- (SpeakerRegion)region:(NSData *)pcm;
- (nullable NSArray<NSNumber *> *)embedding:(NSData *)pcm;
@end
NS_ASSUME_NONNULL_END
