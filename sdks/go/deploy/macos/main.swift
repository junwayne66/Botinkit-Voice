import AppKit
import WebKit
import AVFoundation
import OSLog

@MainActor
final class VoiceApp: NSObject, NSApplicationDelegate, WKNavigationDelegate, WKUIDelegate, WKScriptMessageHandlerWithReply {
    private let store = ProfileStore.local()
    private let speakerModel = SpeakerModel(directory: Bundle.main.resourceURL!.appendingPathComponent("Speaker"))
    private var profileRequest: String?
    private var room: SpeakerRoom?
    private var serverMatch = false
    private var callGuests = false
    private var speakerScope = 0
    private var historyAccess: [String:(read:String, remove:String)] = [:]
    private var micWindow: MicWindow?
    private let host = Process()
    private let lifetime = Pipe()
    private let output = Pipe()
    private var entry: URL?
    private var window: NSWindow?
    private var closing = false
    private var audio: VoiceAudio?
    private var clock: Timer?
    private var notifying = false
    private var outputGeneration = 0
    private var frames = 0, voiced = 0, peakBacklog = 0
    private var callID: String?
    private let log = Logger(subsystem: "com.botinkit.voice.mac", category: "audio")

    func applicationDidFinishLaunching(_ notification: Notification) {
        for event in [NSWorkspace.willSleepNotification, NSWorkspace.screensDidSleepNotification,
                      NSWorkspace.sessionDidResignActiveNotification] {
            NSWorkspace.shared.notificationCenter.addObserver(self, selector: #selector(clearProfileKey(_:)), name: event, object: nil)
        }
        let permission = AVCaptureDevice.authorizationStatus(for: .audio).rawValue
        log.info("microphone authorization state=\(permission, privacy: .public)")
        let menu = NSMenu()
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "退出 Botinkit-Voice", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        menu.addItem(withTitle: "", action: nil, keyEquivalent: "").submenu = appMenu
        let fileMenu = NSMenu(title: "窗口")
        fileMenu.addItem(withTitle: "关闭", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")
        menu.addItem(withTitle: "", action: nil, keyEquivalent: "").submenu = fileMenu
        NSApp.mainMenu = menu

        let bundle = Bundle.main.bundleURL.appendingPathComponent("Contents")
        host.executableURL = bundle.appendingPathComponent("MacOS/h5-agent")
        // Finder launches may have no Docker CLI on PATH.
        if let docker = NSWorkspace.shared.urlForApplication(withBundleIdentifier: "com.docker.docker") {
            let cli = docker.appendingPathComponent("Contents/Resources/bin/docker")
            if FileManager.default.isExecutableFile(atPath: cli.path) {
                var environment = ProcessInfo.processInfo.environment
                environment["VOICE_DOCKER_BIN"] = cli.path
                host.environment = environment
            }
        }
        host.arguments = ["-mac-docker", "-root", bundle.appendingPathComponent("Resources/web").path]
        if let alias = UserDefaults.standard.string(forKey: "ASRHost"), !alias.isEmpty {
            host.arguments?.append(contentsOf: ["-asr-host", alias])
        }
        host.standardInput = lifetime
        host.standardOutput = output
        host.standardError = FileHandle.nullDevice
        host.terminationHandler = { [weak self] _ in
            Task { @MainActor in self?.failed() }
        }
        do { try host.run() } catch { failed(); return }
        // The child binds an ephemeral loopback socket before publishing this URL.
        let handle = output.fileHandleForReading
        DispatchQueue.global().async {
            let data = (try? handle.readToEnd()) ?? Data()
            let line = String(data: data, encoding: .utf8)?.trimmingCharacters(in: .newlines)
            DispatchQueue.main.async { self.load(line) }
        }
    }

    private func load(_ line: String?) {
        guard !closing else { return }
        guard let line, let url = URL(string: line), let port = url.port,
              (1...65535).contains(port), line == "http://127.0.0.1:\(port)/" else { failed(); return }
        entry = url
        let config = WKWebViewConfiguration()
        config.websiteDataStore = .nonPersistent()
        config.userContentController.addScriptMessageHandler(self, contentWorld: .page, name: "voiceAudio")
        if #available(macOS 14.0, *) {
            config.preferences.inactiveSchedulingPolicy = .none
        }
        let view = WKWebView(frame: .zero, configuration: config)
        view.navigationDelegate = self
        view.uiDelegate = self
        let frame = NSRect(x: 0, y: 0, width: 490, height: 660)
        let window = NSWindow(contentRect: frame, styleMask: [.titled, .closable, .miniaturizable, .resizable],
                              backing: .buffered, defer: false)
        self.window = window
        window.isReleasedWhenClosed = false
        window.title = "Botinkit-Voice"
        window.titleVisibility = .hidden
        window.contentMinSize = NSSize(width: 365, height: 510)
        window.contentView = view
        window.center()
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
        view.load(URLRequest(url: url))
    }

    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction,
                 decisionHandler: @escaping @MainActor @Sendable (WKNavigationActionPolicy) -> Void) {
        decisionHandler(action.targetFrame?.isMainFrame == true && action.request.url == entry ? .allow : .cancel)
    }

    func webView(_ webView: WKWebView, requestMediaCapturePermissionFor origin: WKSecurityOrigin,
                 initiatedByFrame frame: WKFrameInfo, type: WKMediaCaptureType,
                 decisionHandler: @escaping @MainActor @Sendable (WKPermissionDecision) -> Void) {
        decisionHandler(.deny)
    }

    // Native-only management. JSON goes over a private pipe to the same
    // certificate-pinned host as calls. Never put a template in argv or UI.
    private func voiceService(_ fields: [String:Any], meetings: Bool = false, tasks: Bool = false) async throws -> [String:Any] {
        let data = try JSONSerialization.data(withJSONObject:fields)
        let binary = host.executableURL!
        let environment = host.environment
        let bytes = try? await Task.detached {
            let process = Process(), input = Pipe(), output = Pipe()
            process.executableURL = binary
            process.environment = environment
            process.arguments = [tasks ? "-mac-tasks" : (meetings ? "-mac-meetings" : "-mac-voiceprints")]
            process.standardInput = input
            process.standardOutput = output
            process.standardError = FileHandle.nullDevice
            try process.run()
            try input.fileHandleForWriting.write(contentsOf:data)
            try input.fileHandleForWriting.close()
            let result = try output.fileHandleForReading.readToEnd()
            process.waitUntilExit()
            guard process.terminationStatus == 0, let result else { throw SpeakerError.service }
            return result
        }.value
        guard let bytes, let result = try? JSONSerialization.jsonObject(with:bytes) as? [String:Any] else { throw SpeakerError.service }
        return result
    }

    // Keep the two purpose-bound grants out of the web view.
    private func historyAction(_ op: String, _ body: [String:Any]) async throws -> Any {
        if op == "profile.historyClose" {
            historyAccess.removeAll()
            return true
        }
        let offset = body["offset"] as? Int ?? 0
        var request: [String:Any] = ["offset":offset]
        switch op {
        case "profile.historyList":
            if offset == 0 { historyAccess.removeAll() }
            request["op"] = "list"
        case "profile.historyRead", "profile.historyRemove":
            guard let id = body["key"] as? String, let grant = historyAccess[id] else { throw SpeakerError.invalid }
            let read = op == "profile.historyRead"
            request["op"] = read ? "read" : "remove"
            request["grant"] = read ? grant.read : grant.remove
            request["id"] = id
        default: throw SpeakerError.invalid
        }
        var result = try await voiceService(request, meetings:true)
        guard callID == nil, !closing else { throw SpeakerError.invalid }
        if let list = result["meetings"] as? [[String:Any]] {
            result["meetings"] = list.compactMap { item -> [String:Any]? in
                var row = item
                guard let id = row["id"] as? String,
                      let read = row.removeValue(forKey:"read") as? String,
                      let remove = row.removeValue(forKey:"remove") as? String else { return nil }
                historyAccess[id] = (read,remove)
                return row
            }
        }
        return result
    }

    private func profileAction(_ op: String, _ id: String, _ body: [String:Any],
                               _ view: WKWebView?) async throws -> Any {
        if op == "profile.cancel" {
            if profileRequest == id { closeAudio() }
            return true
        }
        guard callID == nil, profileRequest == nil, !closing else { throw SpeakerError.invalid }
        if op.hasPrefix("profile.history") { return try await historyAction(op,body) }
        if op == "profile.access" {
            return FileManager.default.fileExists(atPath:store.file.path)
        }
        if op == "profile.list" || op == "profile.memoryDefaults" {
            let result = try await voiceService(["op":"list"])
            guard callID == nil, !closing else { throw SpeakerError.invalid }
            let profiles = result["profiles"] as? [[String:Any]] ?? []
            if op == "profile.memoryDefaults" {
                return profiles.compactMap { $0["autoMemory"] as? Bool == true ? $0["key"] as? String : nil }
            }
            return profiles
        }
        if op == "profile.legacy" || op == "profile.unlock" {
            let library = try await store.read(interactive: op == "profile.unlock")
            guard callID == nil, !closing else { throw SpeakerError.invalid }
            return library.map { profile -> [String:Any] in
                ["key":profile.id.uuidString, "name":profile.name,
                 "hasSupplement":profile.supplement != nil, "hasQuestion":profile.question != nil]
            }
        }
        let key = body["key"] as? String ?? ""
        let consent = body["consent"] as? Bool == true
        profileRequest = id
        defer { if profileRequest == id { closeAudio() } }
        var request: [String:Any] = ["id":key, "model":"campplus-53cab20ba8f2eb2f/192", "consent":consent]
        switch op {
        case "profile.import", "profile.removeLocal":
            guard op == "profile.removeLocal" || consent else { throw SpeakerError.invalid }
            var library = try await store.read(interactive:false)
            guard let i = library.firstIndex(where:{$0.id.uuidString == key}),
                  profileRequest == id, !closing else { throw SpeakerError.invalid }
            if op == "profile.removeLocal" {
                library.remove(at:i)
                try await store.save(library)
                return true
            }
            let member = library[i]
            request["op"] = "create"
            request["name"] = member.name
            request["intro"] = member.intro
            request["feature"] = member.feature
            if let supplement = member.supplement { request["supplement"] = supplement }
            if let question = member.question { request["question"] = question }
        case "profile.memories", "profile.memory", "profile.forget":
            request["op"] = String(op.dropFirst("profile.".count))
            if op == "profile.forget" { request["item"] = body["item"] as? String ?? "" }
            let result = try await voiceService(request)
            guard profileRequest == id, !closing else { return "closed" }
            return result
        case "profile.delete":
            request["op"] = "remove"
        case "profile.edit":
            let (name, intro) = try profileFields(body)
            request["op"] = "edit"
            request["name"] = name
            request["intro"] = intro
            request["dropSupplement"] = body["dropSupplement"] as? Bool == true
            request["dropQuestion"] = body["dropQuestion"] as? Bool == true
        case "profile.enroll", "profile.supplement", "profile.question":
            if op == "profile.enroll" {
                let (name, intro) = try profileFields(body)
                request["op"] = "create"
                request["id"] = UUID().uuidString
                request["name"] = name
                request["intro"] = intro
            } else {
                guard consent, let member = UUID(uuidString:key) else { throw SpeakerError.invalid }
                let roster = try await voiceService(["op":"list"])
                guard profileRequest == id, !closing,
                      let profiles = roster["profiles"] as? [[String:Any]],
                      profiles.contains(where:{ ($0["key"] as? String) == member.uuidString.lowercased() })
                else { throw SpeakerError.invalid }
                request["op"] = op == "profile.question" ? "question" : "supplement"
            }
            request["feature"] = try await recordTemplate(body,id,view,question:op == "profile.question")
            // Capture has stopped. Only the template remains in memory until
            // the caller submits this sample or closes the editor.
            guard let view, !closing, profileRequest == id else { throw CancellationError() }
            let save: Bool = await withCheckedContinuation { done in
                view.callAsyncJavaScript("return await window.__confirmSample(id)",arguments:["id":id],in:nil,in:.page) { result in
                    done.resume(returning: (try? result.get() as? Bool) == true)
                }
            }
            guard save else { throw CancellationError() }
        default: throw SpeakerError.invalid
        }
        guard profileRequest == id, !closing else { return "closed" }
        _ = try await voiceService(request)
        log.info("VFS profile update succeeded")
        return true
    }

    private func recordTemplate(_ body: [String:Any], _ id: String, _ view: WKWebView?, question: Bool = false) async throws -> [Float] {
        guard body["consent"] as? Bool == true else { throw SpeakerError.invalid }
        guard await AVCaptureDevice.requestAccess(for:.audio) else { throw EnrollmentFailure.denied }
        guard profileRequest == id, !closing else { throw CancellationError() }
        let engine = VoiceAudio()
        audio = engine
        let ok = await startDuplex(engine)
        guard ok, audio === engine, profileRequest == id, !closing else { throw SpeakerError.unavailable }
        engine.capture(true, generation:1)
        let clip = try await enrollmentAudio(engine,id,view,question:question)
        engine.stop()
        audio = nil
        return try await speakerModel.enroll(clip.data,midpoint:clip.midpoint)
    }

    private func profileFields(_ body: [String:Any]) throws -> (String,String) {
        guard let name = (body["name"] as? String)?.trimmingCharacters(in:.whitespacesAndNewlines),
              let intro = body["intro"] as? String, !name.isEmpty, name.count <= 24,
              name.rangeOfCharacter(from:.controlCharacters) == nil, intro.count <= 300 else {
            throw SpeakerError.invalid
        }
        return (name,intro)
    }

    private func enrollmentAudio(_ engine: VoiceAudio, _ id: String, _ view: WKWebView?, question: Bool) async throws -> EnrollmentClip {
        var clip = EnrollmentClip(question:question)
        var previous = -1, continued = false
        defer { log.info("enrollment voiced_ms=\(clip.voiced * 20, privacy: .public)") }
        let until = ContinuousClock.now + .seconds(16)
        while audio === engine, !closing, ContinuousClock.now < until {
            let percent = clip.progress
            if previous < 0 || percent - previous >= 4 || (percent == 100 && previous < 100) || continued != clip.needsMore {
                previous = percent
                continued = clip.needsMore
                view?.callAsyncJavaScript("window.__enrollProgress?.(id,percent,more)",
                    arguments:["id":id,"percent":percent,"more":continued],in:nil,in:.page,completionHandler:nil)
            }
            try await Task.sleep(for:.milliseconds(15))
            guard audio === engine, !closing else { throw CancellationError() }
            let local = NSMutableArray()
            guard let tick = engine.tick(local) else { continue }
            guard tick["fault"] == nil, tick["gap"] == nil else { throw EnrollmentFailure.captureInterrupted }
            let packets = tick["frames"] as? [[String:Any]] ?? []
            guard let samples = local as? [Data], samples.count == packets.count else { throw EnrollmentFailure.captureInterrupted }
            for (bytes, packet) in zip(samples, packets) {
                if try clip.append(bytes, speech:packet["speech"] as? Bool == true) { return clip }
            }
        }
        guard audio === engine, !closing else { throw CancellationError() }
        throw clip.shortage
    }

    private func identify(_ body: [String:Any], id: String) async -> [String:Any] {
        let unknown = ["tag":"unknown"]
        let scope = body["scope"] as? Int ?? 0
        guard scope == speakerScope, let generation = body["generation"] as? UInt32, generation == micWindow?.generation,
              let piece = body["piece"] as? Int,
              let first = body["first"] as? Int, let last = body["last"] as? Int else { return unknown }
        guard let clip = micWindow?.slice(first:first,last:last) else {
            log.info("speaker result=window_miss")
            return unknown
        }
        let spans = await speakerModel.turns(clip.pcm,voicedMS:clip.voicedMS,leadMS:clip.leadMS)
        guard id == callID, scope == speakerScope, generation == micWindow?.generation, room != nil else { return unknown }
        var rows: [[String:Any]] = []
        for span in spans {
            // Bound a short span by its own VAD frames, never another speaker's.
            let ms = spans.count == 1 ? clip.voicedMS :
                micWindow?.slice(first:first+span.start,last:first+span.end-1)?.voicedMS ?? 0
            var sample = span.sample
            if case .voice(let vector,let duration,let core,let focused) = sample {
                sample = ms < 440 ? .unknown : .voice(vector,voicedMS:min(ms,duration),core:core,focused:focused)
            }
            guard let label = room?.identify(sample) else { return unknown }
            var row: [String:Any] = ["tag":label.tag,"start":span.start,"end":span.end]
            if serverMatch, case .voice(let vector, let duration, let core, let focused) = sample {
                row["feature"] = vector.base64
                row["core"] = core?.base64 ?? ""
                row["ms"] = duration
                row["focused"] = focused ? "1":"0"
                log.info("speaker probe voiced_ms=\(duration, privacy: .public) piece=\(piece, privacy: .public)")
            } else {
                let result = label.tag.count == 1 ? "guest" : label.tag
                log.info("speaker result=\(result, privacy: .public) voiced_ms=\(ms, privacy: .public) piece=\(piece, privacy: .public)")
            }
            rows.append(row)
        }
        if rows.count == 1 { return rows[0] }
        log.info("speaker spans=\(rows.count, privacy: .public)")
        return ["tag":"mixed","spans":rows]
    }

    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage,
                               replyHandler reply: @escaping @MainActor @Sendable (Any?, String?) -> Void) {
        let origin = message.frameInfo.securityOrigin
        guard !closing, message.frameInfo.isMainFrame, origin.protocol == "http", origin.host == "127.0.0.1",
              origin.port == entry?.port, message.webView?.url == entry,
              let body = message.body as? [String: Any], let op = body["op"] as? String,
              let id = body["id"] as? String else { reply(nil, "invalid"); return }

        if ["task.list", "task.cancel", "task.read"].contains(op) {
            let key = body["key"] as? String ?? ""
            Task { @MainActor in
                do {
                    let result = try await voiceService(["op": String(op.dropFirst(5)), "id": key], tasks: true)
                    reply(result, nil)
                } catch { reply(nil, "unavailable") }
            }
            return
        }

        if op.hasPrefix("profile.") {
            Task { @MainActor in
                do { reply(try await profileAction(op,id,body,message.webView),nil) }
                catch let reason as EnrollmentFailure {
                    log.info("enrollment result=\(reason.rawValue, privacy: .public)")
                    reply(reason.rawValue,nil)
                }
                catch is CancellationError { reply("closed",nil) }
                catch SpeakerError.invalid { reply("retry",nil) }
                catch SpeakerError.locked { reply("locked",nil) }
                catch SpeakerError.service { reply("service",nil) }
                catch {
                    switch op {
                    case "profile.import", "profile.removeLocal", "profile.unlock", "profile.legacy":
                        reply("localStore",nil)
                    default:
                        reply(error as? SpeakerError == .unavailable ? "unavailable" : "service",nil)
                    }
                }
            }
            return
        }
        if op == "open" && callID == nil && profileRequest == nil {
            historyAccess.removeAll()
            callID = id
            Task { @MainActor in
                let granted = await AVCaptureDevice.requestAccess(for: .audio)
                guard callID == id, !closing else { reply(nil,"closed"); return }
                guard granted else { callID = nil; reply("denied",nil); return }
                var unavailable = false, history = false
                if body["history"] as? Bool == true, body["context"] as? Bool == true {
                    let result = try? await voiceService(["op":"allow","id":id,"consent":true],meetings:true)
                    guard callID == id, !closing else { reply(nil,"closed"); return }
                    history = result?["enabled"] as? Bool == true
                }
                // Advertise the model, not a room. No samples or participant
                // features are collected by the grouping path before consent.
                let roomGroups = await speakerModel.ready()
                guard callID == id, !closing else { reply(nil,"closed"); return }
                if body["segments"] as? Bool == true {
                    callGuests = body["temporary"] as? Bool == true
                    if body["match"] as? Bool == true {
                        let selected = body["selection"] as? [String] ?? []
                        let result = try? await voiceService(["op":"bind","id":id,"consent":true,
                            "selection":selected,"online_name":body["onlineName"] as? Bool == true,
                            "use_memory":body["useMemory"] as? Bool == true])
                        guard callID == id, !closing else { reply(nil,"closed"); return }
                        unavailable = result == nil
                        serverMatch = result?["enabled"] as? Bool == true
                    }
                    if callGuests || serverMatch {
                        if roomGroups { room = SpeakerRoom(profiles:[],temporary:callGuests) }
                        else { serverMatch = false; unavailable = true }
                    }
                }
                let engine = VoiceAudio()
                audio = engine
                let ready = await startDuplex(engine)
                guard callID == id, audio === engine, !closing else { reply(nil, "closed"); return }
                guard ready else {
                    log.error("voice processing unavailable")
                    closeAudio()
                    reply(nil, "unavailable")
                    return
                }
                guard let view = message.webView else { closeAudio(); reply(nil,"closed"); return }
                // WebKit may clamp JS timers to one second in an occluded window.
                let timer = Timer(timeInterval: 0.01, repeats: true) { [weak self, weak view] _ in
                    MainActor.assumeIsolated {
                        if let view { self?.tick(view) }
                    }
                }
                clock = timer
                RunLoop.main.add(timer, forMode: .common)
                if engine.virtualInput { log.info("audio started split=1 dsp=1 vad=1") }
                else { log.info("audio started vp=1 vad=1") }
                reply(["segments":room != nil,"roomGroups":roomGroups,"match":serverMatch,"unavailable":unavailable,"history":history],nil)
            }
            return
        }
        guard id == callID else { reply(nil, "closed"); return }
        if op == "close" { closeAudio(); reply(true, nil); return }
        guard let audio else { reply(nil, "closed"); return }
        switch op {
        case "scope":
            guard let scope = body["scope"] as? Int, scope >= speakerScope else { reply(nil, "invalid"); return }
            if scope == speakerScope { reply(true, nil); return }
            speakerScope = scope
            if body["withdrawn"] as? Bool == true {
                room = nil
                micWindow = nil
                serverMatch = false
                callGuests = false
            } else {
                micWindow?.resetScope()
                let guests = callGuests || body["groups"] as? Bool == true
                room = guests || serverMatch ? SpeakerRoom(profiles:[],temporary:guests) : nil
            }
            log.info("speaker scope=\(scope, privacy: .public) active=\(self.room != nil, privacy: .public)")
        case "speaker":
            Task { @MainActor in reply(await identify(body,id:id),nil) }
            return
        case "uplink":
            guard let queued = body["queued"] as? UInt32 else { reply(nil,"invalid"); return }
            log.info("uplink gap queued_bytes=\(queued, privacy: .public)")
        case "caption":
            guard let revision = body["revision"] as? UInt32, let final = body["final"] as? Bool,
                  let corrected = body["corrected"] as? Bool else { reply(nil,"invalid"); return }
            log.info("caption revision=\(revision, privacy: .public) final=\(final, privacy: .public) corrected=\(corrected, privacy: .public)")
        case "voice":
            guard let index = body["index"] as? UInt32 else { reply(nil,"invalid"); return }
            log.info("voice selected index=\(index, privacy: .public)")
        case "capture":
            guard let generation = body["generation"] as? UInt32 else { reply(nil,"invalid"); return }
            micWindow = generation != 0 ? MicWindow(generation:generation) : nil
            audio.capture(generation != 0, generation: generation)
        case "localName":
            guard let tag = body["speaker"] as? String, let voice = body["voice"] as? String else {
                reply(nil,"invalid"); return
            }
            let text: String
            if let name = room?.registeredName(for:tag) {
                text = "你的登记称呼是，\(name)。"
            } else if body["locked"] as? Bool == true {
                text = "声纹库已锁定，我还不能确认你的称呼。"
            } else {
                text = "这句话我没能确认你的称呼。"
            }
            let generation = outputGeneration
            Task { @MainActor in
                guard callID == id, self.audio === audio, generation == outputGeneration else { reply(nil,"closed"); return }
                let pcm = await audio.prepareName(text, voice:voice)
                guard callID == id, self.audio === audio, generation == outputGeneration else { reply(nil,"closed"); return }
                let matched = room?.registeredName(for:tag) != nil
                log.info("local name matched=\(matched, privacy: .public) synthesized=\(pcm != nil, privacy: .public)")
                reply(["text":text,"pcm":pcm?.base64EncodedString() ?? ""],nil)
            }
            return
        case "write":
            guard let bytes = body["pcm"] as? String, let pcm = Data(base64Encoded: bytes) else {
                log.error("audio fault=invalid_pcm")
                reply(nil, "invalid"); return
            }
            guard audio.enqueue(pcm) else {
                log.error("audio fault=playback_rejected bytes=\(pcm.count, privacy: .public)")
                reply(nil, "output overflow"); return
            }
        case "flush":
            let rendered = audio.flush()
            outputGeneration += 1
            log.info("playback cleared rendered=\(rendered, privacy: .public)")
            reply(NSNumber(value: rendered), nil)
            return
        case "finish": audio.finish()
        default: reply(nil, "invalid"); return
        }
        reply(true, nil)
    }

    // A route change during Bluetooth startup stops AVAudioEngine even when
    // start() returns success. Reuse its connected nodes before opening WSS.
    private func startDuplex(_ engine: VoiceAudio) async -> Bool {
        guard engine.start() else { return false }
        var restarts = 0
        for _ in 0..<18 {
            try? await Task.sleep(for: .milliseconds(100))
            guard audio === engine, !closing else { return false }
            if engine.startupReady() { return true }
            if !engine.isRunning {
                guard restarts < 2 else { return false }
                restarts += 1
                log.info("audio route restart=\(restarts, privacy: .public)")
                guard engine.start() else { return false }
            }
        }
        log.error("audio clocks stalled")
        return false
    }

    private func tick(_ view: WKWebView) {
        let local = NSMutableArray()
        guard !notifying, let id = callID, let data = audio?.tick(local) else { return }
        if let cause = data["cause"] as? String { log.error("audio fault=\(cause, privacy: .public)") }
        if data["gap"] as? Bool == true { log.error("input gap") }
        if let packets = data["frames"] as? [[String:Any]], !packets.isEmpty {
            if let gen = data["generation"] as? UInt32, gen == micWindow?.generation {
                if room == nil {
                    micWindow?.skip(packets.count)
                } else if let samples = local as? [Data], samples.count == packets.count {
                    for (bytes, frame) in zip(samples, packets) {
                        micWindow?.append(bytes, speech: frame["speech"] as? Bool == true)
                    }
                } else {
                    micWindow = nil
                }
            }
            let previous = frames
            peakBacklog = max(peakBacklog, data["pending"] as? Int ?? 0)
            frames += packets.count
            voiced += packets.filter { $0["speech"] as? Bool == true }.count
            if previous == 0 || frames / 100 != previous / 100 {
                log.info("capture frames=\(self.frames, privacy: .public) voiced=\(self.voiced, privacy: .public) max_pending=\(self.peakBacklog, privacy: .public)")
            }
        }
        notifying = true
        view.callAsyncJavaScript("window.__voiceTick?.(id, generation, data)",
                                arguments: ["id":id, "generation":outputGeneration, "data":data],
                                in: nil, in: .page) { [weak self] result in
            guard let self, callID == id else { return }
            notifying = false
            if case .failure = result { closeAudio(); failed() }
        }
    }

    private func closeAudio() {
        clock?.invalidate()
        clock = nil
        notifying = false
        outputGeneration = 0
        frames = 0
        voiced = 0
        peakBacklog = 0
        callID = nil
        profileRequest = nil
        room = nil
        speakerScope = 0
        historyAccess.removeAll()
        serverMatch = false
        callGuests = false
        micWindow = nil
        audio?.stop()
        audio = nil
        log.info("audio closed")
    }

    func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
        if callID != nil || profileRequest != nil { closeAudio() }
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        closeAudio()
        failed()
    }

    private func failed() {
        guard !closing else { return }
        closing = true
        closeAudio()
        let alert = NSAlert()
        alert.messageText = "通话服务连接已关闭"
        alert.runModal()
        NSApp.terminate(nil)
    }

    @objc private func clearProfileKey(_ notification: Notification) {
        Task { await store.clearKey() }
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { true }

    func applicationWillTerminate(_ notification: Notification) {
        closing = true
        closeAudio()
        try? lifetime.fileHandleForWriting.close()
    }
}

let app = NSApplication.shared
let delegate = VoiceApp()
app.setActivationPolicy(.regular)
app.delegate = delegate
app.run()
