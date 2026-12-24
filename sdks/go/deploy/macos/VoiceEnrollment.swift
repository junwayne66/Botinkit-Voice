import Foundation

// Local speaker frames follow the uplink sample clock. The server refers
// to sample positions, not its receipt time or a timer.
struct MicWindow {
    // Match the VFS 60 s input limit, including the lead and trailing silence.
    // Retain the onset during the 3 s upper bound on a local speaker request.
    static let maxSeconds = 60
    private static let capacity = (maxSeconds + 3) * 50
    private var frames = Array(repeating:(pcm:Data(), speech:false), count:capacity)
    private var cursor = 0
    let generation: UInt32
    init(generation: UInt32) { self.generation = generation }

    // Keep the uplink cursor monotonic, but never match a clip across rooms.
    mutating func resetScope() {
        frames = Array(repeating:(pcm:Data(), speech:false), count:Self.capacity)
    }

    // Outside an opted-in room advance only the 20 ms uplink clock.
    mutating func skip(_ count: Int) { cursor += count }

    mutating func append(_ bytes: Data, speech: Bool) {
        frames[cursor % Self.capacity] = (bytes, speech)
        cursor += 1
    }

    func slice(first: Int, last: Int) -> (pcm: Data, voicedMS: Int, leadMS: Int)? {
        guard first >= 0, last >= first, first % 320 == 0, last % 320 == 319,
              last / 320 < cursor, first / 320 >= cursor - Self.capacity,
              last - first < Self.maxSeconds * 16000 else { return nil }
        var clip = Data(capacity:2*(last-first+1))
        var voicedMS = 0, leadMS = 0
        for n in (first/320)...(last/320) {
            let frame = frames[n % Self.capacity]
            guard !frame.pcm.isEmpty else { return nil }
            clip.append(frame.pcm)
            if frame.speech { voicedMS += 20 }
            else if voicedMS == 0 { leadMS += 20 }
        }
        return (clip, voicedMS, leadMS)
    }
}

enum EnrollmentFailure: String, Error {
    case noVoice, tooShort, mixed, inconsistent, modelUnavailable, captureInterrupted, overloaded, denied
}

// Keep the onset of each phrase, but don't let a long pause become one of
// the speaker comparison windows. One frame is 20 ms of local-only PCM.
struct EnrollmentClip {
    static let leadMS = 120
    private static let minimum = 250
    private let maximum: Int
    private var frames = 0, quiet = 0
    private var preRoll = Data()
    private var voiceEnds = [Int]()
    private(set) var data = Data()
    init(question: Bool = false) {
        maximum = question ? 400 : 300
    }
    var voiced: Int { voiceEnds.count }
    var progress: Int { min(100, voiced * 100 / Self.minimum) }
    var needsMore: Bool { voiced > 0 && voiced < Self.minimum && quiet >= 50 }
    var midpoint: Int? { voiced >= Self.minimum ? voiceEnds[voiced / 2 - 1] : nil }
    var shortage: EnrollmentFailure {
        if frames == 0 || voiced >= Self.minimum { return .captureInterrupted }
        return voiced < 10 ? .noVoice : .tooShort
    }

    mutating func append(_ packet: [String:Any]) throws -> Bool {
        guard let value = packet["pcm"] as? String, let bytes = Data(base64Encoded:value),
              bytes.count == 640, let speech = packet["speech"] as? Bool else { throw SpeakerError.invalid }
        return try append(bytes, speech:speech)
    }

    mutating func append(_ bytes: Data, speech: Bool) throws -> Bool {
        frames += 1
        if speech {
            // Up to 120 ms before each onset, at most 2 s across the sample.
            let room = 100 * 640 - (data.count - voiced * 640)
            data.append(preRoll.suffix(room))
            preRoll.removeAll(keepingCapacity:true)
            data.append(bytes)
            voiceEnds.append(data.count)
            quiet = 0
        } else {
            preRoll.append(bytes)
            if preRoll.count > Self.leadMS * 32 { preRoll.removeFirst(640) }
            quiet += 1
        }
        if voiced >= Self.minimum && (quiet >= 30 || voiced >= maximum || frames >= 600) { return true }
        if frames >= 600 { throw shortage }
        return false
    }
}
