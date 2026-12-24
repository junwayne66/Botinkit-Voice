import Foundation
import CryptoKit
import os

// Run with a private temporary directory of synthetic 16 kHz mono fixtures.
@main
struct SpeakerTests {
    static func main() async throws {
        let root = URL(fileURLWithPath: CommandLine.arguments[1])
        let media = URL(fileURLWithPath: CommandLine.arguments[2])
        let storePath = root.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: storePath) }
        let key = SymmetricKey(size: .bits256)
        let lookups = OSAllocatedUnfairLock(initialState: [Bool]())
        let storage = ProfileStore(folder: storePath) { interactive in
            lookups.withLock { $0.append(interactive) }
            guard interactive else { throw SpeakerError.locked }
            return key
        }
        let model = SpeakerModel(directory: media)
        func pcm(_ id:Int, _ name:String) throws -> Data {
            try Data(contentsOf: root.appendingPathComponent("\(id)-\(name).raw"))
        }
        let zero = Data(count: 6 * 32000)
        do {
            _ = try await model.enroll(zero)
            fatalError("must not enroll silence")
        } catch EnrollmentFailure.tooShort {}
        var overloaded = try pcm(0, "enroll").prefix(8*32000)
        let rails = [Int16](repeating: .min,count: 4000)
        overloaded.replaceSubrange(0..<8000, with:rails.withUnsafeBytes { Data($0) })
        do {
            _ = try await model.enroll(overloaded)
            fatalError("must not enroll a clipped microphone")
        } catch EnrollmentFailure.overloaded {}
        if case .voice = await model.extract(overloaded, voicedMS:5000) {
            fatalError("must not match a clipped microphone")
        }
        var profiles = [VoiceProfile]()
        for i in 0...1 {
            let template = try await model.enroll(try pcm(i, "enroll").prefix(8*32000))
            profiles.append(VoiceProfile(name: "local-\(i)", intro: "private-description", feature: template))
        }
        try await storage.save(profiles)
        try await storage.checkAccess()
        let reopened = try await storage.read(interactive:false)
        _ = try await storage.read()
        precondition(lookups.withLock { $0 } == [true])
        await storage.clearKey()
        do {
            _ = try await storage.read(interactive:false)
            fatalError("dialing may not ask to unlock the key")
        } catch SpeakerError.locked {}
        _ = try await storage.read()
        _ = try await storage.read(interactive:false)
        precondition(lookups.withLock { $0 } == [true,false,true])
        precondition(reopened.map(\.id) == profiles.map(\.id))
        let file = try Data(contentsOf: storage.file)
        precondition(file.range(of: Data("private-description".utf8)) == nil)
        let wrong = ProfileStore(folder:storePath,key:{ _ in SymmetricKey(size:.bits256) })
        let unreadable = try? await wrong.read()
        precondition(unreadable == nil)
        let denied = ProfileStore(folder:storePath,key:{ _ in throw SpeakerError.locked })
        do {
            try await denied.checkAccess()
            fatalError("locked archive must be visible before dialing")
        } catch SpeakerError.locked {}
        do {
            _ = try await denied.read()
            fatalError("denied key must block reads")
        } catch SpeakerError.locked {}
        let retried = try await storage.read()
        precondition(retried.map(\.id) == profiles.map(\.id))
        let unchanged = try Data(contentsOf:storage.file)
        precondition(unchanged == file)
        // A primary-only profile must still open. An additional microphone
        // must not change the original enrollment, name or roster size.
        precondition(reopened.allSatisfy { $0.supplement == nil })
        var updated = reopened
        updated[0].supplement = reopened[0].feature
        try await storage.save(updated)
        let saved = try await storage.read(interactive:false)
        precondition(saved.map(\.id) == reopened.map(\.id))
        precondition(saved[0].feature == reopened[0].feature && saved[0].supplement == saved[0].feature)
        precondition(saved[0].name == reopened[0].name && saved[0].intro == reopened[0].intro)
        precondition(saved[1].supplement == nil)
        // A file written before the question field existed decodes without migration.
        precondition(saved.allSatisfy { $0.question == nil })
        let natural = try await model.enroll(try pcm(0,"natural").prefix(8*32000))
        updated[0].question = natural
        try await storage.save(updated)
        let triple = try await storage.read(interactive:false)
        precondition(triple.map(\.id) == saved.map(\.id) && triple[0].question == natural)
        precondition(triple[0].feature == saved[0].feature && triple[0].supplement == saved[0].supplement)
        precondition(triple[0].name == saved[0].name && triple[0].intro == saved[0].intro && triple[1].question == nil)
        let everyday = try pcm(0,"daily")
        let spokenQuestion = await model.extract(Data(count:240*32)+everyday, voicedMS:everyday.count/32, leadMS:240)
        var naturalRoom = SpeakerRoom(profiles:triple,temporary:false)
        precondition(naturalRoom.identify(spokenQuestion).name == saved[0].name)
        updated[0].question = [1]
        try await storage.save(updated)
        do {
            _ = try await storage.read()
            fatalError("invalid question accepted")
        } catch SpeakerError.invalid {}
        updated[0].question = nil
        try await storage.save(updated)
        let removed = try await storage.read()
        precondition(removed[0].question == nil && removed[0].feature == saved[0].feature &&
                     removed[0].supplement == saved[0].supplement)
        updated[0].supplement = [1]
        try await storage.save(updated)
        do {
            _ = try await storage.read()
            fatalError("invalid additional template accepted")
        } catch SpeakerError.invalid {}
        try await storage.save(reopened)
        let firstSpeaker = try pcm(0,"red"), secondSpeaker = try pcm(1,"blue")
        let answer = try pcm(0,"natural")
        let joined = firstSpeaker + Data(count:5120) + secondSpeaker
        let ranges = await model.turns(joined, voicedMS:joined.count/32, leadMS:0)
        precondition(ranges.count == 2 && ranges[0].end == ranges[1].start &&
                     ranges.first?.start == 0 && ranges.last?.end == joined.count/2,
                     "lost a speaker transition")
        var check = SpeakerRoom(profiles:reopened,temporary:true)
        precondition(check.identify(ranges[0].sample).name == reopened[0].name)
        precondition(check.identify(ranges[1].sample).name == reopened[1].name)
        let returns = await model.turns(joined + Data(count:5120) + answer,voicedMS:(joined.count+answer.count)/32)
        precondition(returns.count >= 2)
        // Similar voices can occupy the same activity slot in a shared window.
        let pause = Data(count:2560)
        let nearby = firstSpeaker + pause + (try pcm(2,"blue"))
        let shared = await model.turns(nearby,voicedMS:nearby.count/32)
        precondition(shared.count == 2 && abs(shared[0].end - firstSpeaker.count/2) <= 4800,
                     "two voices merged across a short pause")
        for id in 0...3 {
            let same = try pcm(id,"red") + pause + pcm(id,"blue")
            let one = await model.turns(same,voicedMS:same.count/32)
            precondition(one.count == 1, "one speaker split across a pause")
        }
        let a=[UInt8](repeating:1,count:70), b=[UInt8](repeating:2,count:72)
        let overlap=[UInt8](repeating:5,count:15)
        precondition(SpeakerModel.boundaries(Data(a+b+a))?.count == 2)
        precondition(SpeakerModel.boundaries(Data(a+overlap+b)) == nil)
        precondition(SpeakerModel.boundaries(Data(a+Array(b.prefix(8))+a)) == nil)
        precondition(SpeakerModel.boundaries(Data(a+[0,0,0]+a)) == [])
        // Re-analysing the two-second margin can truncate the previous speaker.
        // Ignore only a duplicate of an already established cut in that margin.
        let clipped = Data(Array(a.prefix(8))+b)
        precondition(SpeakerModel.boundaries(clipped) == nil)
        precondition(SpeakerModel.boundaries(clipped, previousCut:2240) == [])
        precondition(SpeakerModel.boundaries(clipped, previousCut:15040) == nil)
        precondition(SpeakerModel.boundaries(Data(a+Array(b.prefix(8))+a), previousCut:2240) == nil)
        precondition(SpeakerModel.boundaries(Data(Array(a.prefix(8))+overlap+b), previousCut:2240) == nil)
        var room = SpeakerRoom(profiles: reopened, temporary: true)
        var matrix = Array(repeating:Array(repeating:0,count:5),count:4)
        var matched = 0, named = 0, noGuess = 0
        var ids = [Int:String]()
        for name in ["red","blue","invite","idle","normal","self"] {
            for i in 0...3 {
                let clip = try pcm(i, name)
                let before = Date()
                let sample = await model.extract(clip, voicedMS:clip.count/32)
                let result = room.identify(sample)
                print("sample",i,name,result.tag,Int(-before.timeIntervalSinceNow*1000),"ms")
                if result.tag == "unknown" || result.tag == "mixed" { matrix[i][4] += 1; noGuess += 1; continue }
                if i < 2 {
                    precondition(result.name == profiles[i].name, "wrong or missing member name")
                    named += 1
                } else { precondition(result.name == nil, "unregistered voice got a member name") }
                let column = Int(result.tag.utf8.first!)-65
                precondition((0..<4).contains(column))
                matrix[i][column] += 1
                if ids[i] == nil { ids[i] = result.tag }
                if ids[i] == result.tag { matched += 1 }
                precondition(!ids.contains(where: { $0.key != i && $0.value == result.tag }), "merged two speakers")
            }
        }
        print("matched", matched, "named", named, "uncertain", noGuess)
        print("rows: registered 1,2; temporary 1,2. columns: A,B,C,D,uncertain",matrix)
        for i in 0..<4 { precondition(matrix[i][i] >= 5 && matrix[i][i]+matrix[i][4]==6) }
        var noGroup = SpeakerRoom(profiles: reopened, temporary: false)
        let unknown = await model.extract(try pcm(2,"red"), voicedMS:3000)
        precondition(noGroup.identify(unknown).tag == "unknown")
        let alone = await model.extract(try pcm(0,"blue"), voicedMS:2800)
        precondition(noGroup.identify(alone).name == reopened[0].name)
        // A long leading/trailing interval falsely marked active by the capture
        // VAD is not a second person. Use the full clip for the overlap check.
        let solo = try pcm(0,"blue")
        let quietEdge = Data(count:solo.count)
        for interval in [quietEdge + solo, solo + quietEdge] {
            let sample = await model.extract(interval, voicedMS:interval.count/32, leadMS:240)
            precondition(noGroup.identify(sample).name == reopened[0].name, "quiet edge yielded a false speaker change")
        }
        var newRoom = SpeakerRoom(profiles: [], temporary: true)
        guard case .voice(let one, _, _, _) = alone else { fatalError("missing speaker") }
        let briefMatch = LocalSample.voice(one, voicedMS: 800)
        precondition(newRoom.identify(briefMatch).tag == "unknown")
        precondition(newRoom.identify(alone).tag == "A")
        precondition(newRoom.identify(briefMatch).tag == "A")
        let brief = await model.extract(try pcm(0,"blue").prefix(3200), voicedMS:100)
        precondition(room.identify(brief).tag == "unknown")
        var mixed = try pcm(0,"red")
        let other = try pcm(1,"blue")
        mixed.withUnsafeMutableBytes { a in other.withUnsafeBytes { b in
            let x = a.bindMemory(to: Int16.self), y = b.bindMemory(to: Int16.self)
            for n in 0..<min(x.count,y.count) { x[n] = x[n]/2 + y[n]/2 }
        }}
        let together = await model.extract(mixed, voicedMS:3000)
        let switched = await model.extract(try pcm(0,"red") + pcm(1,"blue"), voicedMS:6000)
        print("overlap",room.identify(together).tag,"speaker change",room.identify(switched).tag)
        precondition(room.identify(together).tag == "mixed")
        precondition(room.identify(switched).tag == "mixed")
        do {
            _ = try await model.enroll(try pcm(0,"red") + pcm(1,"blue"))
            fatalError("must not enroll a change of speaker")
        } catch EnrollmentFailure.mixed {} catch EnrollmentFailure.inconsistent {}
        let interruption = try pcm(3,"enroll").prefix(48_000) + pcm(2,"enroll").dropFirst(48_000).prefix(144_000)
        do {
            _ = try await model.enroll(Data(interruption))
            fatalError("must not mix a short second speaker into the profile")
        } catch EnrollmentFailure.mixed {} catch EnrollmentFailure.inconsistent {}
        var tied = SpeakerRoom(profiles:[reopened[0],reopened[0]],temporary:true)
        precondition(tied.identify(alone).tag == "unknown")
        // A weak first utterance must not become a guest who then competes
        // with a clear match for the registered speaker.
        let member = VoiceProfile(name:"member",intro:"",feature:[1,0,0])
        var short = SpeakerRoom(profiles:[member],temporary:false)
        let partial: [Float] = [0.70,sqrt(0.51),0]
        precondition(short.identify(.voice(partial,voicedMS:660)).tag == "unknown")
        precondition(short.identify(.voice(partial,voicedMS:660,core:[0,1,0])).tag == "unknown")
        let weak: [Float] = [0.66,sqrt(1-0.66*0.66),0]
        precondition(short.identify(.voice(partial,voicedMS:660,core:weak)).tag == "unknown")
        precondition(short.identify(.voice(weak,voicedMS:660,core:[1,0,0])).tag == "unknown")
        let corroborated: [Float] = [0.68,sqrt(1-0.68*0.68),0]
        precondition(short.identify(.voice(partial,voicedMS:660,core:corroborated)).name == member.name)
        precondition(short.identify(.voice(corroborated,voicedMS:660,core:partial)).name == member.name)
        precondition(short.identify(.voice(corroborated,voicedMS:660,core:corroborated)).tag == "unknown")
        precondition(short.identify(.voice([0.8,0.6,0],voicedMS:1400,focused:true)).tag == "unknown")
        precondition(short.identify(.voice([1,0,0],voicedMS:1400,focused:true)).name == member.name)
        let greeting = LocalSample.voice(partial,voicedMS:660,core:partial)
        precondition(short.identify(greeting).name == member.name)
        var dual = member
        dual.supplement = [0,0,1]
        var twoMics = SpeakerRoom(profiles:[dual],temporary:true)
        let original = twoMics.identify(.voice([1,0,0],voicedMS:1500))
        let alternate = twoMics.identify(.voice([0,0,1],voicedMS:1500))
        precondition(original.name == member.name && alternate.name == member.name && original.tag == alternate.tag)
        let otherView: [Float] = [0.6,sqrt(0.15),0.70]
        precondition(twoMics.identify(.voice(partial,voicedMS:660,core:otherView)).tag == "unknown")
        precondition(twoMics.identify(.voice(otherView,voicedMS:660,core:otherView)).name == member.name)
        let narrow: [Float] = [0.4,sqrt(0.2775),0.75]
        precondition(twoMics.identify(.voice(narrow,voicedMS:5200)).tag == "unknown")
        let narrowShort: [Float] = [0.4,sqrt(0.35),0.70]
        precondition(twoMics.identify(.voice(narrowShort,voicedMS:1200,core:narrowShort)).tag == "unknown")
        let partialFirst = twoMics.identify(.voice([0.4,0.3,sqrt(0.75)],voicedMS:7240))
        let partialLast = twoMics.identify(.voice(narrowShort,voicedMS:1140,core:narrowShort))
        precondition(partialFirst.name == member.name && partialFirst.reason == "matched")
        precondition(partialLast.tag == "unknown" && partialLast.name == nil && partialLast.reason == "channel")
        precondition(short.identify(.voice(partial,voicedMS:660,core:[0,1,0])).reason == "views")
        precondition(short.identify(.voice(weak,voicedMS:660)).reason == "weak")
        precondition(tied.identify(alone).reason == "tie")
        precondition(twoMics.identify(.mixed).tag == "mixed")
        var three = dual
        three.question = [0,1,0]
        var daily = SpeakerRoom(profiles:[three],temporary:true)
        let q = LocalSample.voice([0,1,0],voicedMS:3860)
        let known = daily.identify(q)
        precondition(known.name == member.name && daily.registeredName(for:known.tag) == member.name)
        precondition(daily.identify(.voice([1,0,0],voicedMS:3400)).tag == known.tag)
        precondition(daily.identify(.voice([0,0,1],voicedMS:3400)).tag == known.tag)
        precondition(daily.identify(.unknown).tag == "unknown" && daily.identify(.mixed).tag == "mixed")
        // An extra question is not allowed to qualify via the short-word relaxation.
        let borderline: [Float] = [0.6,0.8,0]
        precondition(daily.identify(.voice(borderline,voicedMS:3860)).tag == "unknown")
        precondition(daily.identify(.voice(borderline,voicedMS:680,core:borderline)).tag == "unknown")
        // Two near-identical views of a longer phrase can both weakly match
        // the wrong person. A normal match on one view is enough.
        let lookalike: [Float] = [0.718,sqrt(1-0.718*0.718),0]
        precondition(daily.identify(.voice(lookalike,voicedMS:1408,core:lookalike)).tag == "unknown")
        precondition(daily.identify(.voice(lookalike,voicedMS:1408,core:[1,0,0])).name == member.name)
        precondition(daily.identify(.voice(lookalike,voicedMS:720,core:lookalike)).name == member.name)
        precondition(short.identify(.voice(lookalike,voicedMS:1408,core:lookalike)).name == member.name)
        // A near-tie still matters if a competing question falls just below the strong threshold.
        var rival = VoiceProfile(name:"rival",intro:"",feature:[0,0,1])
        let close: [Float] = [0,0.85,sqrt(1-0.85*0.85)]
        rival.question = [0,0.8,-0.6]
        let strongBase = VoiceProfile(name:"base",intro:"",feature:close)
        var nearQuestion = SpeakerRoom(profiles:[strongBase,rival],temporary:false)
        precondition(nearQuestion.identify(q).tag == "unknown")
        // A question below even the support floor must not veto a clear short match.
        rival.question = [0,0.66,sqrt(1-0.66*0.66)]
        let clear = VoiceProfile(name:"clear",intro:"",feature:[sqrt(1-0.74*0.74),0.74,0])
        var weakRival = SpeakerRoom(profiles:[clear,rival],temporary:false)
        precondition(weakRival.identify(q).name == clear.name)
        var same = dual
        same.question = same.feature
        var samePerson = SpeakerRoom(profiles:[same],temporary:false)
        precondition(samePerson.identify(.voice([1,0,0],voicedMS:1000)).name == member.name)
        let stranger = VoiceProfile(name:"other",intro:"",feature:[0,0,1])
        var conflict = SpeakerRoom(profiles:[dual,stranger],temporary:false)
        precondition(conflict.identify(.voice([0,0,1],voicedMS:2000)).tag == "unknown")
        var identical = SpeakerRoom(profiles:saved,temporary:true)
        precondition(identical.registeredName(for:"A") == nil)
        let identified = identical.identify(alone)
        precondition(identified.name == reopened[0].name)
        precondition(identical.registeredName(for:identified.tag) == identified.name)
        precondition(identical.registeredName(for:"unknown") == nil)
        var ambiguousRoom = SpeakerRoom(profiles:[member,member],temporary:true)
        precondition(ambiguousRoom.identify(greeting).tag == "unknown")
        var withGuest = SpeakerRoom(profiles:[member],temporary:true)
        precondition(withGuest.identify(.voice([0,1,0],voicedMS:1500)).tag == "A")
        precondition(withGuest.registeredName(for:"A") == nil)
        precondition(withGuest.identify(greeting).tag == "unknown")
        var variable = SpeakerRoom(profiles:[member], temporary:true)
        // A similar guest remains ambiguous even after a long utterance.
        precondition(variable.identify(.voice([0.70,sqrt(0.51),0],voicedMS:3600)).tag == "unknown")
        precondition(variable.identify(.voice([0.6,0.8,0],voicedMS:1500)).tag == "unknown")
        precondition(variable.identify(.voice([0.66,sqrt(1 - 0.66*0.66),0],voicedMS:4000)).tag == "unknown")
        precondition(variable.identify(.voice([0.6,0.8,0],voicedMS:3000)).tag == "unknown")
        let established = variable.identify(.voice([0.8,0.6,0],voicedMS:3000))
        precondition(established.name == member.name)
        let visitor = variable.identify(.voice([0,0,1],voicedMS:2000))
        precondition(visitor.name == nil && visitor.tag != established.tag)
        precondition(variable.identify(.voice([0.6,0.8,0],voicedMS:1500)).tag == "unknown")
        precondition(variable.identify(.voice([0.8,0.6,0],voicedMS:1500)).tag == established.tag)
        precondition(variable.identify(.mixed).tag == "mixed")
        var similar = SpeakerRoom(profiles:[member], temporary:true)
        let ambiguous = LocalSample.voice([0.6,0.8,0],voicedMS:3000)
        precondition(similar.identify(ambiguous).tag == "unknown")
        let anonymous = similar.identify(ambiguous)
        precondition(anonymous.name == nil && anonymous.tag == "A")
        precondition(similar.identify(.voice([0.8,0.6,0],voicedMS:3000)).tag == "unknown")
        precondition(variable.identify(.combine([[0.6,0.8,0],[1,0,0]],voicedMS:11000)).tag == "mixed")
        precondition(variable.identify(.combine([[1,0,0],[0.8,0.6,0]],voicedMS:11000)).name == member.name)
        var ring = MicWindow(generation:1)
        for value in 0..<3150 {
            ring.append(Data(repeating:UInt8(value%255),count:640), speech:value < 20)
        }
        let window = ring.slice(first:0,last:320*3000-1)!
        precondition(window.pcm.count == 3000*640 && window.pcm.first == 0 && window.pcm.last == UInt8(2999%255))
        precondition(window.voicedMS == 400)
        var lead = MicWindow(generation:2)
        for n in 0..<45 { lead.append(Data(count:640),speech:n>=12) }
        precondition(lead.slice(first:0,last:45*320-1)?.leadMS == 240)
        precondition(lead.slice(first:12*320,last:45*320-1)?.leadMS == 0)
        lead.resetScope()
        precondition(lead.slice(first:12*320,last:45*320-1) == nil)
        lead.append(Data(count:640),speech:true)
        precondition(lead.slice(first:44*320,last:46*320-1) == nil)
        precondition(lead.slice(first:45*320,last:46*320-1)?.voicedMS == 20)
        lead.resetScope()
        lead.skip(8000)
        lead.append(Data(count:640),speech:true)
        precondition(lead.slice(first:8045*320,last:8047*320-1) == nil)
        precondition(lead.slice(first:8046*320,last:8047*320-1)?.voicedMS == 20)
        let padded = try pcm(0,"red").prefix(12800) + Data(count:64000)
        let tooQuiet = await model.extract(padded,voicedMS:window.voicedMS)
        precondition(room.identify(tooQuiet).tag == "unknown")
        precondition(ring.slice(first:0,last:320*3001-1)==nil)
        precondition(ring.slice(first:320*1500,last:320*1502-1)?.pcm.count==1280)
        precondition(ring.slice(first:0,last:320*1502)==nil)
        precondition(ring.slice(first:-320,last:319)==nil && ring.slice(first:320,last:319)==nil)
        ring.append(Data(count:640),speech:false)
        precondition(ring.slice(first:0,last:319)==nil)
        let longSwitch = try pcm(0,"red") + pcm(0,"blue") + pcm(0,"red") + pcm(1,"blue")
        let changedSpeaker = await model.extract(longSwitch, voicedMS:12000)
        precondition(room.identify(changedSpeaker).tag == "mixed")
        let quiet: [String:Any] = ["speech":false,"pcm":Data(count:640).base64EncodedString()]
        let reading = try pcm(0,"enroll")
        func frame(_ n:Int) -> [String:Any] {
            ["speech":true,"pcm":reading.subdata(in:n*640..<(n+1)*640).base64EncodedString()]
        }
        var enrollment = EnrollmentClip()
        for n in 1...300 {
            let done = try enrollment.append(frame(n-1))
            precondition(done == (n == 300))
        }
        precondition(enrollment.progress == 100 && enrollment.data.count == 6*32000)
        // A natural question may run past the reading clip's six-second cap.
        var questionClip = EnrollmentClip(question:true)
        for n in 1...400 {
            let done = try questionClip.append(frame((n-1)%300))
            precondition(done == (n == 400))
        }
        precondition(questionClip.data.count == 8*32000 && questionClip.progress == 100)
        var conversational = EnrollmentClip(question:true)
        for n in 0..<160 { _ = try conversational.append(frame(n)) }
        for _ in 0..<45 { _ = try conversational.append(quiet) }
        for n in 0..<170 {
            let done = try conversational.append(frame(n))
            precondition(!done)
        }
        for n in 1...30 {
            let done = try conversational.append(quiet)
            precondition(done == (n == 30))
        }
        precondition(conversational.voiced == 330)
        var paused = EnrollmentClip()
        for n in 0..<70 { _ = try paused.append(frame(n)) }
        for _ in 0..<110 { _ = try paused.append(quiet) }
        precondition(paused.progress == 28 && paused.needsMore)
        for n in 70..<250 { _ = try paused.append(frame(n)) }
        for n in 1...30 {
            let done = try paused.append(quiet)
            precondition(done == (n == 30))
        }
        precondition(paused.progress == 100 && !paused.needsMore && paused.data.count == 256*640)
        precondition(paused.midpoint == 131*640)
        let voice = try await model.enroll(paused.data,midpoint:paused.midpoint)
        precondition(noGroup.identify(.voice(voice,voicedMS:5120)).name == reopened[0].name)
        precondition(EnrollmentClip().shortage == .captureInterrupted)
        for count in [0,60,249] {
            var incomplete = EnrollmentClip()
            do {
                for n in 0..<600 { _ = try incomplete.append(n < count ? frame(n) : quiet) }
                fatalError("waiting must not manufacture voiced time")
            } catch let reason as EnrollmentFailure {
                precondition(reason == (count == 0 ? .noVoice : .tooShort))
            }
        }
        try await storage.save([])
        let empty = try await storage.read()
        precondition(empty.isEmpty && !FileManager.default.fileExists(atPath: storage.file.path))
        print("speaker tests OK")
    }
}
