import Foundation
import CryptoKit
import Security

struct VoiceProfile: Codable, Sendable {
    let id: UUID
    var name: String
    var intro: String
    let feature: [Float]
    var supplement: [Float]?
    var question: [Float]?

    init(name: String, intro: String, feature: [Float]) {
        self.id = UUID()
        self.name = name
        self.intro = intro
        self.feature = feature
    }

    // Each person competes once. A question can win only on strong evidence,
    // but a close runner-up still counts when comparing different people.
    func bestMatch(_ sample: [Float]) -> (score: Float, template: [Float], evidence: Float) {
        var score = similarity(feature,sample)
        var template = feature
        if let supplement {
            let other = similarity(supplement,sample)
            if other > score { score = other; template = supplement }
        }
        guard let question else { return (score,template,score) }
        let natural = similarity(question,sample)
        if natural >= LocalSample.strongMatch && natural > score { return (natural,question,natural) }
        // Weak question matches must not veto another person's short greeting.
        return (score,template,natural >= LocalSample.support ? max(score,natural) : score)
    }
}

enum SpeakerError: Error { case locked, unavailable, invalid, service }

extension Array where Element == Float {
    // The supported Apple Silicon host and VFS wire representation are little-endian.
    var base64: String { withUnsafeBytes { Data($0).base64EncodedString() } }
}

// Keychain prompts and disk access must not block the main actor. A locked
// item fails only that request. Reopen to retry; never reset a protected store.
actor ProfileStore {
    let folder: URL
    private let loadKey: @Sendable (Bool) throws -> SymmetricKey
    private var cachedKey: SymmetricKey?
    init(folder:URL, key:@escaping @Sendable (Bool) throws -> SymmetricKey) {
        self.folder = folder
        self.loadKey = key
    }

    func clearKey() { cachedKey = nil }

    func checkAccess() throws {
        if FileManager.default.fileExists(atPath:file.path) { _ = try key(interactive:false) }
    }

    private func key(interactive: Bool) throws -> SymmetricKey {
        if let cachedKey { return cachedKey }
        let value = try loadKey(interactive)
        cachedKey = value
        return value
    }
    nonisolated var file: URL { folder.appendingPathComponent("profiles-v1.box") }

    static func local() -> ProfileStore {
        let support = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        let base = support.appendingPathComponent("Botinkit-Voice/LocalVoices", isDirectory: true)
        return keyed(folder:base,service:"com.botinkit.voice.mac.local-voices")
    }

    // Local, non-synchronizing login keychain. No cloud keychain or fallback file.
    static func keyed(folder base: URL, service: String) -> ProfileStore {
        return ProfileStore(folder: base) { interactive in
            let item: [String:Any] = [kSecClass as String:kSecClassGenericPassword,
                kSecAttrService as String:service,
                kSecAttrAccount as String:"profile-key-v1",
                kSecAttrSynchronizable as String:false]
            var result: CFTypeRef?
            var query = item
            query[kSecReturnData as String] = true
            let status: OSStatus
            if interactive {
                status = SecItemCopyMatching(query as CFDictionary, &result)
            } else {
                // The file-based login keychain ignores kSecUseAuthenticationUIFail.
                // Scope this process setting to one synchronous lookup, without awaiting.
                var previous: DarwinBoolean = true
                guard SecKeychainGetUserInteractionAllowed(&previous) == errSecSuccess,
                      SecKeychainSetUserInteractionAllowed(false) == errSecSuccess else { throw SpeakerError.locked }
                defer { SecKeychainSetUserInteractionAllowed(previous.boolValue) }
                status = SecItemCopyMatching(query as CFDictionary, &result)
            }
            if status == errSecSuccess, let value = result as? Data, value.count == 32 {
                return SymmetricKey(data: value)
            }
            guard interactive, status == errSecItemNotFound,
                  !FileManager.default.fileExists(atPath: base.appendingPathComponent("profiles-v1.box").path) else {
                throw SpeakerError.locked
            }
            let created = SymmetricKey(size: .bits256)
            var add = item
            add[kSecValueData as String] = created.withUnsafeBytes { Data($0) }
            add[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
            guard SecItemAdd(add as CFDictionary,nil) == errSecSuccess else { throw SpeakerError.locked }
            return created
        }
    }

    func read(interactive: Bool = true) throws -> [VoiceProfile] {
        guard FileManager.default.fileExists(atPath: file.path) else { return [] }
        let box = try AES.GCM.SealedBox(combined: Data(contentsOf:file))
        let data = try AES.GCM.open(box, using:key(interactive:interactive), authenticating:Self.model)
        let profiles = try JSONDecoder().decode([VoiceProfile].self,from:data)
        func valid(_ template: [Float]) -> Bool {
            template.count == 192 && abs(similarity(template,template)-1) < 0.001
        }
        guard profiles.count <= 14, Set(profiles.map(\.id)).count == profiles.count,
              profiles.allSatisfy({ valid($0.feature) && ($0.supplement.map(valid) ?? true) &&
                                    ($0.question.map(valid) ?? true) })
            else { throw SpeakerError.invalid }
        return profiles
    }

    private static let model = Data("local-profiles/1/campplus-53cab20ba8f2eb2f/192".utf8)

    func save(_ profiles: [VoiceProfile]) throws {
        let fs = FileManager.default
        if profiles.isEmpty {
            if fs.fileExists(atPath:file.path) { try fs.removeItem(at:file) }
            return
        }
        try fs.createDirectory(at:folder,withIntermediateDirectories:true,attributes:[.posixPermissions:0o700])
        try fs.setAttributes([.posixPermissions:0o700],ofItemAtPath:folder.path)
        var url = folder
        var flags = URLResourceValues()
        flags.isExcludedFromBackup = true
        try url.setResourceValues(flags)
        let data = try JSONEncoder().encode(profiles)
        guard let box = try AES.GCM.seal(data,using:key(interactive:true),authenticating:Self.model).combined else { throw SpeakerError.unavailable }
        try box.write(to:file,options:.atomic)
        try fs.setAttributes([.posixPermissions:0o600],ofItemAtPath:file.path)
    }
}

private func similarity(_ a: [Float], _ b: [Float]) -> Float {
    guard !a.isEmpty, a.count == b.count else { return -1 }
    return zip(a,b).reduce(0) { $0 + $1.0 * $1.1 }
}

enum LocalSample: Sendable {
    case mixed, unknown, voice([Float], voicedMS: Int, core: [Float]? = nil, focused: Bool = false)
    static let match: Float = 0.72
    // Short-phrase display only. The second view corroborates the first,
    // not a second speaker observation or a new enrollment.
    static let support: Float = 0.67, shortMatch: Float = 0.69, margin: Float = 0.09
    static let stableSpeechMS = 1200
    static let possibleMember: Float = 0.50, strongMatch: Float = 0.82

    static func combine(_ parts: [[Float]], voicedMS: Int) -> Self {
        // Averaging dissimilar windows can create a spurious registered match.
        for (i, v) in parts.enumerated() {
            if parts.prefix(i).contains(where:{ similarity($0,v) < match }) { return .mixed }
        }
        guard var center = parts.first else { return .unknown }
        if parts.count > 1 {
            // Use the whole consistent utterance, not just its onset.
            for vector in parts.dropFirst() {
                for i in center.indices { center[i] += vector[i] }
            }
            let norm = sqrt(similarity(center,center))
            center = center.map { $0/norm }
        }
        return .voice(center, voicedMS: voicedMS)
    }
}

// Half-open 16 kHz sample offsets within a single acknowledged microphone slice.
struct VoiceSpan: Sendable {
    let start: Int
    let end: Int
    let sample: LocalSample
}

// Serial inference keeps native mic/playback callbacks and the WebKit tick independent.
actor SpeakerModel {
    private let directory: URL
    private lazy var engine = SpeakerEngine(directory:directory.path)
    init(directory: URL) { self.directory = directory }
    func ready() -> Bool { engine != nil }

    // Saturation affects matching only. Never remove these frames from ASR.
    private func overloaded(_ pcm: Data) -> Bool {
        pcm.withUnsafeBytes { bytes in
            guard bytes.count.isMultiple(of: 2) else { return true }
            let limit = max(1, bytes.count / 2 / 100)
            var clipped = 0
            for offset in stride(from:0, to:bytes.count, by:2) {
                let x = bytes.loadUnaligned(fromByteOffset:offset, as:Int16.self)
                if x != .min && x != .max { continue }
                clipped += 1
                if clipped >= limit { return true }
            }
            return false
        }
    }

    private func feature(_ pcm: Data) -> [Float]? {
        guard let numbers = engine?.embedding(pcm) else { return nil }
        let vector = numbers.map(\.floatValue)
        let norm = sqrt(similarity(vector,vector))
        guard norm.isFinite, norm > 0 else { return nil }
        return vector.map { $0/norm }
    }

    // Powerset labels refer only to this inference window. A pause can
    // separate two runs of the same voice without changing its identity.
    nonisolated static func boundaries(_ labels: Data, previousCut: Int? = nil) -> [Int]? {
        var runs: [(index: UInt8, first: Int, last: Int, count: Int)] = []
        var overlap = 0, streak = 0
        for (frame, label) in labels.enumerated() {
            if label > 3 {
                overlap += 1
                streak += 1
                if overlap >= 14 || streak >= 6 { return nil }
                continue
            }
            streak = 0
            if label == 0 { continue }
            if runs.last?.index == label {
                let i = runs.count - 1
                runs[i].last = frame
                runs[i].count += 1
            } else {
                runs.append((label, frame, frame, 1))
            }
        }
        let stable = runs.filter { $0.count >= 6 }
        var cuts: [Int] = []
        for (a,b) in zip(stable,stable.dropFirst()) where a.index != b.index {
            // A window may start with the clipped tail of a verified speaker.
            // Ignore only a repeated change within one minimum run of that cut.
            if a.first == 0, let previousCut, b.first * 270 < 16000,
               abs(b.first * 270 - previousCut) < 17 * 270 { continue }
            guard min(a.count,b.count) >= 17 else { return nil }
            let middle = (a.last + 1 + b.first) * 270 / 2
            cuts.append((middle + 160) / 320 * 320)
        }
        return cuts
    }

    // Two speakers can share a segmentation slot. Verify a quiet handoff
    // with independent short and long windows, without consulting profiles.
    private func pauseCuts(_ pcm: Data, start: Int, end: Int) -> [Int] {
        let near = LocalSample.stableSpeechMS * 16
        let wide = 2 * near
        guard end - start >= 2 * wide else { return [] }
        var pauses: [Int] = []
        pcm.withUnsafeBytes { bytes in
            var quiet = 0
            for i in stride(from:start, through:end-320, by:320) {
                if (i..<(i+320)).allSatisfy({ abs(Int(bytes.loadUnaligned(fromByteOffset:2*$0,as:Int16.self))) <= 160 }) {
                    quiet += 1
                    continue
                }
                if quiet >= 3 { pauses.append(i - quiet / 2 * 320) }
                quiet = 0
            }
        }
        var cuts: [Int] = []
        for i in pauses where i - (cuts.last ?? start) >= wide && end - i >= wide {
            guard let left = feature(pcm.subdata(in:2*(i-wide)..<2*i)),
                  let right = feature(pcm.subdata(in:2*i..<2*(i+wide))),
                  similarity(left,right) < LocalSample.match,
                  let a = feature(pcm.subdata(in:2*(i-near)..<2*i)),
                  let b = feature(pcm.subdata(in:2*i..<2*(i+near))),
                  similarity(a,b) < LocalSample.support else { continue }
            cuts.append(i)
        }
        return cuts
    }

    func turns(_ pcm: Data, voicedMS: Int, leadMS: Int = 0) -> [VoiceSpan] {
        let n = pcm.count / 2
        func single(_ sample: LocalSample) -> [VoiceSpan] { [VoiceSpan(start:0,end:n,sample:sample)] }
        guard let engine, voicedMS >= 440, n >= 9600, n <= MicWindow.maxSeconds * 16000 else {
            return single(.unknown)
        }
        // Keep only the middle of each overlap. Class IDs across two
        // windows must never be compared or used as guest IDs.
        var cuts: [Int] = [], start = 0
        while start < n {
            let end = min(start + 8 * 16000, n)
            let audio = pcm.subdata(in:(2*start)..<(2*end))
            guard let labels = engine.activity(audio) else { return single(.unknown) }
            let previousCut = cuts.last.flatMap { $0 >= start ? $0 - start : nil }
            guard let edges = Self.boundaries(labels, previousCut:previousCut) else { return single(.mixed) }
            let lo = start == 0 ? 0 : start + 16000
            let hi = end == n ? end : end - 16000
            cuts += edges.map { $0 + start }.filter { lo <= $0 && $0 < hi }
            guard cuts.count < 6 else { return single(.mixed) }
            if end == n { break }
            start = end - 32000
        }
        // In a group, two louder voices may occupy both dominant slots.
        // Re-evaluate the identified sides once, with their own local IDs.
        var refined: [Int] = []
        for (a,b) in zip([0]+cuts,cuts+[n]) {
            if a > 0 { refined.append(a) }
            if !cuts.isEmpty, b-a >= 24000 && b-a <= 8*16000,
               let labels = engine.activity(pcm.subdata(in:(2*a)..<(2*b))),
               let changes = Self.boundaries(labels) {
                refined += changes.filter { min($0,b-a-$0) >= 7040 }.map { $0+a }
            }
            guard refined.count < 6 else { return single(.mixed) }
        }
        cuts = []
        for (a,b) in zip([0]+refined,refined+[n]) {
            if a > 0 { cuts.append(a) }
            cuts += pauseCuts(pcm,start:a,end:b)
            guard cuts.count < 6 else { return single(.mixed) }
        }
        if cuts.isEmpty { return single(extract(pcm,voicedMS:voicedMS,leadMS:leadMS)) }
        var parts: [VoiceSpan] = []
        for (a,b) in zip([0]+cuts,cuts+[n]) {
            guard b-a >= 7040 else { return single(.mixed) }
            let data = pcm.subdata(in:(2*a)..<(2*b))
            let sample = extract(data,voicedMS:min(voicedMS,(b-a)/16),leadMS:a == 0 ? leadMS : 0)
            // An uncertain span carries no probe. Its neighbours still need
            // exact transcript alignment before VFS can display their names.
            parts.append(.init(start:a,end:b,sample:sample))
        }
        return parts
    }

    func extract(_ pcm: Data, voicedMS: Int, leadMS: Int = 0) -> LocalSample {
        guard let engine, voicedMS >= 440, pcm.count >= 19200, pcm.count <= MicWindow.maxSeconds*32000,
              !overloaded(pcm) else { return .unknown }
        var parts = [[Float]]()
        var start = 0, retainedMS = 0
        while start < pcm.count {
            let end = min(start + 8*32000, pcm.count)
            var data = pcm.subdata(in: start..<end)
            let full = engine.region(data)
            var count = full.sources
            let focus = full.activeBytes
            // Keep overlap evidence from the full capture. If VAD stayed high
            // over a long quiet edge, verify the entire speech span again.
            let trimmed = focus.length > 0 && data.count - focus.length >= 480*32 &&
                          (data.count >= 3*32000 || count == 0)
            if trimmed {
                data = data.subdata(in:focus.location..<NSMaxRange(focus))
                count = engine.region(data).sources
            }
            switch count {
            case 2: return .mixed
            case 1:
                guard let v = feature(data) else { return .unknown }
                // A short handoff may have only one segmentation label. Compare
                // both ends to the whole, without making up a cut or a name.
                let edge = 720 * 32
                if data.count < 3*32000 && focus.length >= 1800*32 {
                    let region = trimmed ? data : data.subdata(in:focus.location..<NSMaxRange(focus))
                    guard let a = feature(Data(region.prefix(edge))), let b = feature(Data(region.suffix(edge))) else { return .unknown }
                    if similarity(a,b) < 0.40 || min(similarity(a,v),similarity(b,v)) < 0.60 {
                        return .mixed
                    }
                }
                if trimmed && end == pcm.count && start == 0 && data.count <= 2*32000 {
                    return .voice(v, voicedMS:min(data.count / 32, voicedMS), focused:true)
                }
                // Segment the full interval first. For short phrases only, also
                // match with the enrollment pre-roll, never cutting voiced frames.
                if !trimmed, pcm.count < 3*32000, voicedMS >= 540, leadMS > EnrollmentClip.leadMS {
                    let core = Data(data.dropFirst((leadMS - EnrollmentClip.leadMS) * 32))
                    return .voice(v, voicedMS:voicedMS, core:feature(core))
                }
                // A short speaker change may collapse into one segmentation class.
                // Cross-check independent subwindows before assigning the whole text.
                if data.count >= 3*32000 {
                    let half = data.count / 4 * 2
                    let first = data.subdata(in:0..<half), second = data.subdata(in:half..<data.count)
                    if let a = feature(first), let b = feature(second), similarity(a,b) < 0.45 {
                        // A dissimilar noise-only half is not a second voice.
                        return engine.region(first).sources > 0 && engine.region(second).sources > 0 ? .mixed : .unknown
                    }
                }
                parts.append(v)
                retainedMS += data.count / 32
            case 0: break
            default: return .unknown
            }
            if end == pcm.count { break }
            start = min(end - 16000,pcm.count - 3*32000)
        }
        return .combine(parts, voicedMS:min(voicedMS, retainedMS))
    }

    func enroll(_ pcm: Data, midpoint: Int? = nil) throws -> [Float] {
        guard let engine else { throw EnrollmentFailure.modelUnavailable }
        let cut = midpoint ?? (pcm.count / 4 * 2)
        guard cut >= 80_000, pcm.count - cut >= 80_000 else { throw EnrollmentFailure.tooShort }
        guard !overloaded(pcm) else { throw EnrollmentFailure.overloaded }
        // Compare two speech-balanced windows once. Running the call classifier on
        // each half would split it again and compare short phonemes or pauses.
        let first = pcm.subdata(in:0..<cut), second = pcm.subdata(in:cut..<pcm.count)
        for window in [pcm, first, second] {
            switch engine.region(window).sources {
            case 1: continue
            case 2: throw EnrollmentFailure.mixed
            case 0: throw EnrollmentFailure.tooShort
            default: throw EnrollmentFailure.modelUnavailable
            }
        }
        guard let a = feature(first), let b = feature(second), let full = feature(pcm) else {
            throw EnrollmentFailure.modelUnavailable
        }
        guard similarity(a,b) >= 0.51 else { throw EnrollmentFailure.inconsistent }
        // A brief interjection can be hidden in both long windows. Compare
        // overlapping 1.5 s excerpts to the same template, not to each other.
        let width = 48_000, last = pcm.count - width
        var start = 0
        while true {
            guard let part = feature(pcm.subdata(in:start..<(start+width))) else {
                throw EnrollmentFailure.modelUnavailable
            }
            guard similarity(part,full) >= 0.45 else { throw EnrollmentFailure.inconsistent }
            if start == last { break }
            start = min(start + 16_000,last)
        }
        return full
    }
}

struct LocalLabel: Sendable {
    var tag: String
    var name: String? = nil
    var reason: String = "matched"
}

struct SpeakerRoom {
    let profiles: [VoiceProfile]
    let temporary: Bool
    private var guests = [[Float]]()
    private var tentative = [[Float]]()
    private var letters = [Int:String]()
    init(profiles: [VoiceProfile], temporary: Bool) {
        self.profiles = profiles
        self.temporary = temporary
    }

    func registeredName(for tag: String) -> String? {
        guard let index = letters.first(where: { $0.value == tag })?.key, index < profiles.count else { return nil }
        return profiles[index].name
    }

    mutating func identify(_ sample: LocalSample) -> LocalLabel {
        let unknown = LocalLabel(tag:"unknown",reason:"uncertain")
        guard case .voice(let feature, let voicedMS, let core, let focused) = sample else {
            if case .mixed = sample { return LocalLabel(tag:"mixed") }
            return unknown
        }
        let members = profiles.map { $0.bestMatch(feature) }
        let visitors = guests.map { similarity($0,feature) }
        let scores = members.map(\.score) + visitors
        let evidence = members.map(\.evidence) + visitors
        let winner: Int
        let member = members.map(\.evidence).max() ?? -1
        if let best = scores.indices.max(by: { scores[$0] < scores[$1] }), scores[best] >= LocalSample.support {
            // A narrow-band microphone can make unrelated speakers sound
            // similar. Require strong evidence when only the extra template
            // supports the match, as for a short island in a long noisy clip.
            if scores[best] < LocalSample.strongMatch {
                if focused { return LocalLabel(tag:"unknown",reason:"focused") }
                if best < profiles.count, profiles[best].supplement != nil,
                   similarity(profiles[best].feature,feature) < LocalSample.possibleMember { return LocalLabel(tag:"unknown",reason:"channel") }
            }
            // Two views of the same short phrase must agree on the same
            // enrolled person. Do not relax guest grouping or mixed speech.
            if scores[best] < LocalSample.match {
                guard best < profiles.count, let core else { return LocalLabel(tag:"unknown",reason:"weak") }
                // Do not assemble two weak views from different templates.
                let support = similarity(members[best].template,core)
                let refined = profiles.map { $0.bestMatch(core).evidence } + guests.map { similarity($0,core) }
                // With a question on file, reserve the two-weak-view fallback
                // for greetings too short to form a stable speaker sample.
                let requireNormal = profiles[best].question != nil && voicedMS >= LocalSample.stableSpeechMS
                guard support >= LocalSample.support,
                      max(scores[best],support) >= (requireNormal ? LocalSample.match : LocalSample.shortMatch),
                      refined.indices.allSatisfy({
                    $0 == best || support - refined[$0] >= LocalSample.margin
                }) else { return LocalLabel(tag:"unknown",reason:"views") }
            }
            if evidence.indices.contains(where: { $0 != best && scores[best] - evidence[$0] < LocalSample.margin }) {
                return LocalLabel(tag:"unknown",reason:"tie")
            }
            if best >= profiles.count && member >= LocalSample.match { return unknown }
            tentative.removeAll { similarity($0,feature) >= LocalSample.match }
            winner = best
        } else {
            guard temporary, voicedMS >= LocalSample.stableSpeechMS, guests.count < 12,
                  member < 0.65, (scores.max() ?? -1) < 0.67 else { return LocalLabel(tag:"unknown",reason:"weak") }
            // A single weak member sample must not compete with a later clear
            // match. Only two distinct turns can establish a similar guest.
            if member >= LocalSample.possibleMember {
                guard voicedMS >= 2400 else { return unknown }
                guard let index = tentative.firstIndex(where: { similarity($0,feature) >= max(LocalSample.match,member + 0.09) }) else {
                    if tentative.count == 12 { tentative.removeFirst() }
                    tentative.append(feature)
                    return unknown
                }
                tentative.remove(at:index)
            }
            winner = scores.count
            guests.append(feature)
        }
        guard letters.count < 26 || letters[winner] != nil else { return unknown }
        let tag = letters[winner] ?? String(UnicodeScalar(65 + letters.count)!)
        letters[winner] = tag
        return LocalLabel(tag: tag, name: winner < profiles.count ? profiles[winner].name : nil)
    }
}
