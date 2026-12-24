package dev.vfs.android

import com.google.gson.JsonObject
import com.google.gson.JsonParser
import java.io.File
import org.junit.Assert.*
import org.junit.Test

class ProtocolTest {
    private val upstream = File("../protocol/uplink.bin").readBytes()
    private val full = File("../protocol/downlink.bin").readBytes()
    private val tail = File("../protocol/tail.bin").readBytes()
    private val session = """{"type":"session.created","session_id":"s","capabilities":{"input_audio":{"codecs":["pcm16"],"sample_rates":[16000],"chunk_period_ms":20,"transcription":"final_only"},"output_audio":{"codecs":["pcm16"],"sample_rate":24000,"chunk_period_ms":20},"interaction_modes":["call"],"supports":{"input_snapshots_v1":false,"board_markdown":false,"playback_ack":true,"session_resume":false}}}"""
    private val started = """{"type":"conversation.started","session_id":"s","conversation_id":"c","mode":"call","server_event_seq":1}"""
    private val created = """{"type":"response.created","conversation_id":"c","response_id":"r","item_id":"i","epoch":1,"server_event_seq":2}"""
    private val events = mutableListOf<JsonObject>()
    private val port = FakeAudio()
    private var currentTime = 1000L
    private val protocol = Protocol("c",port,{ events.add(JsonParser.parseString(it).asJsonObject) },{currentTime})
    private fun count(type: String) = events.count { it["type"].asString == type }

    @Test fun goldenFrames() {
        val pcm = ByteArray(640)
        for (i in 0..319) {
            pcm[2*i] = (i-160).toByte()
            pcm[2*i+1] = ((i-160) shr 8).toByte()
        }
        assertArrayEquals(upstream, uplink(pcm,0,0,1000))
        val queue = Playback(1)
        queue.receive(full)
        queue.receive(full)
        queue.receive(tail)
        assertEquals(544,queue.samples)
        assertArrayEquals(full.copyOfRange(16,976),queue.take())
        assertArrayEquals(tail.copyOfRange(16,144),queue.take())
        assertNull(queue.take())
        assertThrows(IllegalArgumentException::class.java) { Playback(1).receive(tail) }
        assertThrows(IllegalArgumentException::class.java) { Playback(1).receive(tail.clone().also{it[2]=0}) }
        assertThrows(IllegalArgumentException::class.java) { Playback(1).receive(upstream) }
    }

    @Test fun captureClockClassifiesButNeverExtendsTheDeadline() {
        val time=CaptureClock()
        time.arm(200)
        time.beforeRead(299,0)
        assertEquals("deadline_before_read",assertThrows(CaptureGap::class.java) {
            time.beforeRead(300,0)
        }.reason)
        val gap=assertThrows(CaptureGap::class.java) { time.complete(299,300,251,6) }
        assertEquals("deadline_after_read",gap.reason)
        assertEquals(1920L,gap.firstMissing)
        time.arm(400)
        assertEquals("stale_frame",assertThrows(CaptureGap::class.java) {
            time.complete(435,440,339,0)
        }.reason)
        time.complete(435,440,340,0)
        assertThrows(CaptureGap::class.java) { time.beforeRead(535,1) }
    }

    @Test fun captureDeadlineRestartsOnlyInput() {
        protocol.event(session); protocol.event(started); protocol.event(created)
        val old=protocol.playback
        val updates=mutableListOf<VoiceUpdate>()
        protocol.publish={ updates.add(it) }
        protocol.gap(1920,"deadline_after_read")
        assertEquals(VoiceUpdate("gap",epoch=1,reason="deadline_after_read"),updates.single())
        val gap=events.first { it["type"].asString=="input_audio.gap" }
        assertTrue(gap["unknown"].asBoolean)
        assertEquals(0,gap["epoch"].asInt)
        assertEquals(1920,gap["first_ts"].asInt)
        assertEquals("input_audio.started",events.last()["type"].asString)
        assertEquals(1,protocol.captureEpoch)
        assertSame(old,protocol.playback)
        protocol.mute(true)
        protocol.gap(0,"deadline_before_read")
        assertNull(protocol.captureEpoch)
        assertEquals(1,count("input_audio.gap"))
    }

    @Test fun repeatedStallStillSignalsLostAudioBeforeFailure() {
        protocol.event(session); protocol.event(started)
        val updates=mutableListOf<VoiceUpdate>()
        protocol.publish={ updates.add(it) }
        protocol.gap(320,"deadline_before_read")
        currentTime+=4000
        val cause=assertThrows(CaptureGap::class.java) { protocol.gap(640,"stale_frame") }
        assertEquals(VoiceState.AUDIO_FAILURE,failureState(cause))
        assertEquals(2,count("input_audio.gap"))
        assertEquals(2,count("input_audio.started"))
        val last=events.last()
        assertEquals("capture_stall",last["reason"].asString)
        assertEquals(1,last["epoch"].asInt)
        assertEquals(640,last["first_ts"].asInt)
        assertTrue(last["unknown"].asBoolean)
        assertEquals(VoiceUpdate("gap",epoch=1,reason="stale_frame"),updates.last())
    }

    @Test fun separatedStallsCanRecoverAtFiveSeconds() {
        protocol.event(session); protocol.event(started)
        protocol.gap(320,"deadline_before_read")
        currentTime+=5000
        protocol.gap(640,"deadline_after_read")
        assertEquals(2,protocol.captureEpoch)
        assertEquals(2,count("input_audio.gap"))
    }

    @Test fun waitForConversationAndMute() {
        assertNull(protocol.captureEpoch)
        protocol.event(session)
        assertNull(protocol.captureEpoch)
        assertEquals("c-1",events.first()["event_id"].asString)
        protocol.event(started)
        protocol.event(started)
        assertEquals(0, protocol.captureEpoch)
        assertEquals(1,count("input_audio.started"))
        protocol.mute(true)
        assertNull(protocol.captureEpoch)
        protocol.mute(false)
        assertEquals(1, protocol.captureEpoch)
        assertEquals(2,count("input_audio.started"))
        assertTrue(events.all{it["session_id"].asString=="s" && it["conversation_id"].asString=="c"})
        assertThrows(IllegalArgumentException::class.java) { Protocol("c",port,{}, {0}).event(session.replace("16000","8000")) }
    }

    @Test fun interruptKeepsCaptureAndDropsLateAudio() {
        protocol.event(session); protocol.event(started); protocol.event(created)
        protocol.media(full); protocol.interrupt()
        protocol.event(created); protocol.media(tail)
        assertNull(protocol.playback)
        assertEquals(0,protocol.captureEpoch)
        assertEquals(1,count("response.cancel"))
        assertEquals(1,count("playback.stopped"))
        assertEquals(0, events.first{it["type"].asString=="playback.stopped"}["played_ms"].asInt)
    }

    @Test fun mutedHandshakeNeverStartsTheRecorder() {
        protocol.event(session)
        protocol.mute(true)
        protocol.event(started)
        protocol.event(started)
        assertNull(protocol.captureEpoch)
        assertEquals(0,port.recordStarts)
        assertEquals(0,count("input_audio.started"))
        assertEquals(1,count("input_audio_mute.commit"))
        protocol.mute(false)
        assertEquals(1,port.recordStarts)
        assertEquals(0,protocol.captureEpoch)
        assertEquals(1,count("input_audio.started"))
    }

    @Test fun rejectsIncompatibleHelloBeforeCapture() {
        val missingPlaybackPeriod = session.replace(""","sample_rate":24000,"chunk_period_ms":20""", ""","sample_rate":24000""")
        val incompatible = listOf(
            """{"type":"session.created","session_id":"s","capabilities":{}}""",
            session.replace("16000", "8000"),
            session.replace("24000", "16000"),
            session.replace("\"pcm16\"", "\"opus\""),
            session.replace("\"call\"", "\"wake\""),
            session.replace("\"interaction_modes\"", "\"required\":[\"synthetic_feature\"],\"interaction_modes\""),
            session.replace("\"interaction_modes\"", "\"requires_continuous_uplink\":true,\"interaction_modes\""),
            missingPlaybackPeriod,
            session.replace("24000", "\"24000\""),
            session.replaceFirst("{", """{"resumed":true,""")
        )
        for (hello in incompatible) {
            val peer = Protocol("c",port,{ fail("Incompatible hello emitted $it") },{1000L})
            val error = assertThrows(hello, IllegalArgumentException::class.java) { peer.event(hello) }
            assertEquals(VoiceState.CONNECTION_FAILURE, failureState(error, receiving=true))
            assertFalse(peer.connected)
            assertNull(peer.captureEpoch)
        }
        assertEquals(0,port.recordStarts)
    }

    @Test fun malformedCompletionCannotAdvanceTheCursorOrMarkAudioComplete() {
        protocol.event(session)
        protocol.event(started)
        protocol.event(created)
        protocol.media(full)
        for (status in listOf("", ""","status":"unknown"""")) {
            val invalid = """{"type":"response.done","response_id":"r","epoch":1,"server_event_seq":3$status}"""
            val error = assertThrows(IllegalArgumentException::class.java) { protocol.event(invalid) }
            assertEquals(VoiceState.CONNECTION_FAILURE, failureState(error, receiving=true))
            assertFalse(protocol.playback!!.complete)
            assertEquals(2,events.last()["last_server_event_seq"].asInt)
        }
        protocol.event("""{"type":"response.done","response_id":"r","epoch":1,"server_event_seq":3,"status":"failed"}""")
        assertNull(protocol.playback)
        assertEquals(3,events.last()["last_server_event_seq"].asInt)
        assertEquals("flush",events.single { it["type"].asString == "playback.stopped" }["reason"].asString)
    }

    @Test fun peerStopNeedsMatchingReplyAndEpoch() {
        protocol.event(session)
        protocol.event(started)
        protocol.event(created)
        protocol.media(full)
        protocol.media(tail)
        protocol.pump()
        port.head=480
        for (type in listOf("output_audio_buffer.clear", "response.cancel", "barge_in.decision")) {
            protocol.event("""{"type":"$type","response_id":"old","epoch":1,"action":"stop"}""")
            protocol.event("""{"type":"$type","response_id":"r","epoch":0,"action":"stop"}""")
            protocol.event("""{"type":"$type","response_id":"r","action":"stop"}""")
            protocol.event("""{"type":"$type","response_id":"r","epoch":1,"item_id":"old","action":"stop"}""")
            assertEquals(1,protocol.playback?.epoch)
        }
        assertEquals(0,count("playback.stopped"))
        val matched = """{"type":"response.cancel","response_id":"r","epoch":1,"item_id":"i"}"""
        protocol.event(matched)
        protocol.event(matched)
        protocol.media(tail)
        assertNull(protocol.playback)
        assertEquals(0,protocol.captureEpoch)
        val stopped = events.single { it["type"].asString == "playback.stopped" }
        assertEquals(20,stopped["played_ms"].asInt)
        assertEquals(1,port.flushes)
    }

    @Test fun c01ReplayDrainsThenRejectsLateAudioAndSequenceGap() {
        val server = File("../../contracts/v1/cases/C01.json").reader().use {
            JsonParser.parseReader(it).asJsonObject.getAsJsonObject("replay").getAsJsonObject("server")
        }
        val peer = Protocol("c1",port,{ events.add(JsonParser.parseString(it).asJsonObject) },{1000L})
        fun receive(name: String) = peer.event(server[name].toString())

        receive("hello")
        receive("started")
        receive("reply")
        peer.media(full)
        peer.media(tail)
        receive("wrong_reply")
        receive("old_epoch")
        receive("generation_done")
        peer.pump()
        assertEquals(0,port.flushes)
        port.head=544
        peer.pump()
        receive("clear")
        receive("next_reply")
        peer.media(tail)
        assertEquals(0,peer.playback?.samples)
        receive("failed")
        assertEquals(listOf("done", "flush"),
            events.filter { it["type"].asString == "playback.stopped" }.map { it["reason"].asString })
        assertThrows(IllegalArgumentException::class.java) { receive("seq_gap") }
        assertEquals(8,events.last()["last_server_event_seq"].asInt)
    }

    @Test fun muteReleasesCaptureWhilePlaybackKeepsItsIdentity() {
        protocol.mute(true)
        protocol.event(session)
        protocol.media(full)
        protocol.event(started)
        assertFalse(port.recording)
        protocol.mute(false)
        assertEquals(0,protocol.captureEpoch)
        protocol.event(created)
        protocol.media(full)
        protocol.media(tail)
        protocol.pump()
        protocol.mute(true)
        assertFalse(port.recording)
        assertNull(protocol.captureEpoch)
        assertEquals(0,port.flushes)
        assertEquals(1,protocol.playback?.epoch)
        protocol.mute(true)
        protocol.mute(false)
        assertTrue(port.recording)
        assertEquals(1,protocol.captureEpoch)
        protocol.hangup()
        assertFalse(port.recording)
        assertEquals(1,port.flushes)
        assertEquals(listOf(
            "input_audio_mute.commit", "input_audio_unmute.commit", "input_audio.started",
            "input_audio_mute.commit", "input_audio_unmute.commit", "input_audio.started"
        ), events.map { it["type"].asString }.filter { it.startsWith("input_audio") })
    }

    @Test fun stringHeartbeatAckCannotRenewALostConnection() {
        var t=0L
        val p=Protocol("c",port,{}, {t})
        p.mute(true)
        p.event(session)
        p.event(started)
        t=5000; p.pump()
        p.event("""{"type":"session.heartbeat_ack","t":"5000"}""")
        t=10000; p.pump()
        t=15000
        assertThrows(java.net.SocketTimeoutException::class.java) { p.pump() }
    }

    @Test fun captureFailureDuringHandshakeIsLocal() {
        protocol.event(session)
        port.recordFailure = IllegalStateException("AEC unavailable")
        val local = assertThrows(Exception::class.java) { protocol.event(started) }
        assertEquals(VoiceState.AUDIO_FAILURE, failureState(local, receiving=true))
        assertEquals(0,count("input_audio.started"))
        val malformed=assertThrows(Exception::class.java) { protocol.event(session) }
        assertEquals(VoiceState.CONNECTION_FAILURE, failureState(malformed, receiving=true))
    }

    @Test fun onlyCurrentResponseErrorCanFlushPlayback() {
        protocol.event(session); protocol.event(started); protocol.event(created)
        protocol.event("""{"type":"response.created","response_id":"r2","item_id":"i2","epoch":2}""")
        protocol.event("""{"type":"error","fatal":false,"response_id":"r","epoch":1}""")
        protocol.event("""{"type":"error","fatal":false,"response_id":"r2","epoch":1}""")
        assertEquals(2,protocol.playback?.epoch)
        assertEquals(1,count("playback.stopped"))
        protocol.event("""{"type":"error","fatal":false,"response_id":"r2","epoch":2}""")
        assertNull(protocol.playback)
        assertEquals(2,count("playback.stopped"))
        assertThrows(IllegalStateException::class.java) { protocol.event("""{"type":"error","fatal":true}""") }
    }

    @Test fun clearMustMatchAndDoneDrainsBeforeFinalAck() {
        protocol.event(session); protocol.event(started); protocol.event(created)
        protocol.event("""{"type":"output_audio_buffer.clear","response_id":"stale","epoch":1}""")
        protocol.media(full); protocol.media(tail)
        protocol.event("""{"type":"response.done","response_id":"r","epoch":1,"status":"completed"}""")
        protocol.pump()
        assertEquals(0,count("playback.stopped"))
        assertEquals(0,count("playback.started"))
        port.head=544
        protocol.pump()
        assertEquals(1,count("playback.started"))
        assertEquals(1,count("playback.stopped"))
        assertEquals(22,events.last()["played_ms"].asInt)
    }

    @Test fun rejectsOverrunAndWrongTransport() {
        val q=Playback(1)
        for (n in 0..49) q.receive(packet(n))
        assertThrows(IllegalArgumentException::class.java) { q.receive(packet(50)) }
        assertThrows(IllegalArgumentException::class.java){ VoiceConfig("ws://host/vfs","d","dummy") }
        assertThrows(IllegalArgumentException::class.java){ VoiceConfig("wss://host/vfs?x=y","d","dummy") }
    }

    @Test fun authenticatesDeviceAndRejectsEmptyTrustFile() {
        val cfg=VoiceConfig("wss://vfs.invalid/vfs","device","synthetic")
        assertEquals("Bearer synthetic",cfg.request().header("Authorization"))
        assertEquals("device",cfg.request().header("Device-Id"))
        assertEquals("vfs.v1",cfg.request().header("Sec-WebSocket-Protocol"))
        assertFalse(cfg.request().url.toString().contains("synthetic"))
        assertThrows(java.security.cert.CertificateException::class.java) {
            VoiceConfig("wss://vfs.invalid/vfs","device","synthetic",byteArrayOf()).client()
        }
    }

    @Test fun heartbeatWhileMutedAndStaleAcksDoNotMaskDisconnect() {
        var t=0L
        val p=Protocol("c",port,{events.add(JsonParser.parseString(it).asJsonObject)},{t})
        p.event(session); p.event(started); p.mute(true)
        t=5000; p.pump()
        p.event("""{"type":"session.heartbeat_ack","t":5000}""")
        t=10000; p.pump()
        t=15000; p.pump()
        assertEquals(3,count("session.heartbeat"))
        p.event("""{"type":"session.heartbeat_ack","t":5000}""")
        t=20000
        val timeout = assertThrows(java.net.SocketTimeoutException::class.java){p.pump()}
        assertEquals(VoiceState.CONNECTION_FAILURE, failureState(timeout))
        assertEquals(VoiceState.AUDIO_FAILURE, failureState(IllegalStateException()))
    }

    @Test fun progressAndFinalAckUseSameContentAndMonotonicSequence() {
        var t=1000L
        val p=Protocol("c",port,{events.add(JsonParser.parseString(it).asJsonObject)},{t})
        p.event(session); p.event(started); p.event(created)
        for (index in 0..3) p.media(packet(index))
        p.pump()
        t+=40
        port.head=960
        p.pump()
        port.head=1200
        p.interrupt()
        p.event("""{"type":"output_audio_buffer.clear","response_id":"r","epoch":1}""")
        p.pump()
        val reports=events.filter{it["type"].asString in setOf("playback.ack","playback.stopped")}
        assertEquals(listOf("playback.ack","playback.ack","playback.stopped"), reports.map{it["type"].asString})
        assertEquals(listOf(1,2,3), reports.map{it["ack_seq"].asInt})
        assertEquals(listOf(0,40,50),reports.map{it["position_ms"].asInt})
        assertEquals(listOf(0,40,50),reports.map{it["played_ms"].asInt})
        assertEquals("interrupt",reports.last()["reason"].asString)
        reports.forEach {
            assertEquals("r",it["response_id"].asString)
            assertEquals("i",it["item_id"].asString)
            assertEquals(1,it["epoch"].asInt)
            assertEquals("s",it["session_id"].asString)
            assertEquals("c",it["conversation_id"].asString)
        }
    }

    @Test fun crossedRepliesAndNewCaptureNeverShareAudio() {
        protocol.event(session); protocol.event(started); protocol.event(created)
        protocol.media(full)
        protocol.event("""{"type":"response.created","response_id":"r2","item_id":"i2","epoch":2}""")
        protocol.media(tail)
        protocol.event("""{"type":"output_audio_buffer.clear","response_id":"r","epoch":1}""")
        assertEquals(2,protocol.playback?.epoch)
        assertEquals(0,protocol.playback?.samples)
        protocol.hangup()
        assertNull(protocol.captureEpoch)
        assertNull(protocol.playback)
        assertEquals(1,count("conversation.end"))
    }

    @Test fun wrapsSequenceButNotSampleClock() {
        val wire = java.nio.ByteBuffer.wrap(uplink(ByteArray(640),5,65536,4294967297))
            .order(java.nio.ByteOrder.LITTLE_ENDIAN)
        assertEquals(0,wire.getShort(6).toInt())
        assertEquals(65536*320,wire.getInt(8))
        assertEquals(1,wire.getInt(12))
    }

    private val ui = mutableListOf<VoiceUpdate>()
    private val hello = session.replace(":false",":true").replaceFirst("{","""{"resume_token":"first",""")
    private val restored = hello.replace("first","second")
        .replaceFirst("{","""{"resumed":true,"conversation_id":"c",""")
    private val saved = """{"type":"session.snapshot","session_id":"s","conversation_id":"c","base_server_event_seq":5,"mode":"call","input_epoch":2,"output_epoch":3,"muted":false,"policy":"listen_only"}"""
    private val ready = """{"type":"session.ready","session_id":"s","conversation_id":"c","base_server_event_seq":5,"muted":false}"""
    private fun connect(p: Protocol = protocol) {
        p.publish = { ui.add(it) }
        p.event(hello)
        p.event(started.replaceFirst("{","""{"input_snapshots_v1":true,"""))
    }

    private fun transcript(text: String, revision: Int, turn: String="t1", epoch: Int=0, final: Boolean=false) {
        val type = if (final) "completed" else "delta"
        protocol.event("""{"type":"conversation.item.input_audio_transcription.$type","conversation_id":"c","turn_id":"$turn","input_epoch":$epoch,"segment_id":"seg","revision":$revision,"text":"$text","stable_chars":0}""")
    }

    @Test fun negotiatedSnapshotsReplaceSameTurnAndRejectStaleDrafts() {
        connect()
        val request = events.first()
        assertTrue(request["input_snapshots_v1"].asBoolean)
        assertEquals("markdown",request["board_format"].asString)
        transcript("小刺尾",1)
        transcript("小刺尾",1)
        transcript("小刺猬",2,final=true)
        transcript("迟到",3)
        transcript("旧终稿",1,final=true)
        transcript("新轮",1,"t2")
        transcript("旧轮",4,final=true)
        transcript("错代次",2,"t2",1)
        transcript("同版冲突",1,"t2")
        transcript("新轮",1,"t2",final=true)
        transcript("确认",2,"t2",final=true)
        val captions = ui.filter { it.type=="caption" }
        assertEquals(listOf("小刺尾","小刺猬","新轮","确认"),captions.map { it.text })
        assertEquals(listOf(false,true,false,true),captions.map { it.final })
        protocol.event("""{"type":"conversation.response_policy","conversation_id":"c","policy":"listen_only","turn_id":"t2","revision":2}""")
        assertEquals("listen_only",ui.last().policy)
        protocol.event("""{"type":"error","code":"input_gap","fatal":false,"input_epoch":0}""")
        assertEquals(1,protocol.captureEpoch)
        assertEquals("restart",events.last()["reason"].asString)
        transcript("不属于新输入",3)
        assertEquals("policy",ui.last().type)
    }

    @Test fun followUpUsesCumulativeTextAndOnlyExplicitBoardWhileBackchannelLeavesGainAlone() {
        connect()
        val keys = """"conversation_id":"c","turn_id":"t1","revision":2,"epoch":1,"response_id":"r","item_id":"i""""
        protocol.event("""{"type":"response.created",$keys,"purpose":"follow_up"}""")
        assertEquals("follow_up",ui.last().reason)
        val first = """{"type":"response.output_audio_transcript.delta",$keys,"delta":"你想"}"""
        protocol.event(first)
        protocol.event(first.replace("你想","去哪？"))
        protocol.event(first.replace("t1","t2"))
        assertEquals(listOf("你想","你想去哪？"),ui.filter { it.type=="answer" }.map { it.text })
        assertTrue(ui.none { it.type=="board" })
        val board = """{"type":"response.board.display",$keys,"format":"markdown","markdown":"# 展示"}"""
        protocol.event(board.replace("t1","t2"))
        protocol.event(board)
        protocol.event(board)
        assertEquals("# 展示",ui.single { it.type=="board" }.text)
        protocol.media(full); protocol.media(tail); protocol.pump()
        for (action in listOf("duck","pause","resume","stop")) {
            protocol.event("""{"type":"barge_in.decision",$keys,"action":"$action"}""")
            if (action!="stop") assertNotNull(protocol.playback)
        }
        protocol.event(first)
        assertEquals("interrupt",ui.last().reason)
        assertEquals(1,port.flushes)
        assertEquals(0,protocol.captureEpoch)
    }

    @Test fun resumeReconcilesOnlyPlaybackCursorBeforeReadyAndAdvancesBothEpochs() {
        connect()
        protocol.event(created)
        protocol.media(full); protocol.media(tail); protocol.pump()
        port.head=480
        assertTrue(protocol.lost())
        assertFalse(port.recording)
        assertNull(protocol.playback)
        assertEquals(0,count("playback.stopped"))
        protocol.resume()
        val request=events.last()
        assertEquals("session.resume",request["type"].asString)
        assertEquals(2,request["last_server_event_seq"].asInt)
        assertTrue(request["playback_pending"].asBoolean)
        protocol.event(restored)
        val stop=events.last()
        assertEquals("playback.stopped",stop["type"].asString)
        assertEquals("disconnect",stop["reason"].asString)
        assertEquals("estimated",stop["alignment"].asString)
        assertEquals(20,stop["played_ms"].asInt)
        assertEquals(2,stop["ack_seq"].asInt)
        protocol.event(saved)
        protocol.event(created)
        protocol.media(full)
        protocol.pump()
        assertNull(protocol.playback)
        assertNull(protocol.captureEpoch)
        protocol.event(ready)
        assertEquals("resume",ui.last().reason)
        assertEquals("listen_only",ui.last().policy)
        assertEquals(3,protocol.captureEpoch)
        assertEquals(1,count("conversation.start"))
        protocol.event("""{"type":"response.created","response_id":"r2","item_id":"i2","epoch":2,"server_event_seq":6}""")
        assertNull(protocol.playback)
        assertTrue(protocol.lost())
        protocol.resume()
        assertEquals("second",events.last()["resume_token"].asString)
        assertFalse(events.last()["playback_pending"].asBoolean)
    }

    @Test fun interruptedHandshakeNeverRefreshesProofOrOutageWindow() {
        var clock = 0L
        val peer = Protocol("c",port,{ events.add(JsonParser.parseString(it).asJsonObject) },{clock})
        connect(peer)
        assertTrue(peer.lost())
        clock=10000
        peer.resume()
        peer.event(restored)
        peer.event(saved)
        assertTrue(peer.lost())
        clock=30000
        peer.resume()
        assertEquals("first",events.last()["resume_token"].asString)
        assertEquals(1,events.last()["last_server_event_seq"].asInt)
        assertEquals(30000,events.last()["outage_ms"].asInt)
        clock=30001
        assertFalse(peer.lost())
        assertThrows(IllegalStateException::class.java) { peer.resume() }
        assertFalse(port.recording)
    }

    @Test fun resumePreservesEitherMuteAndRequiresNegotiationAndOrderedSnapshot() {
        for (remote in listOf(false,true)) {
            val peer=Protocol("c",port,{}, {1000L})
            connect(peer)
            peer.mute(!remote)
            assertTrue(peer.lost())
            peer.resume()
            peer.event(restored)
            assertThrows(IllegalArgumentException::class.java) { peer.event(ready) }
            peer.event(saved.replace("false",remote.toString()))
            peer.event(ready)
            assertTrue(peer.connected)
            assertTrue(peer.isMuted)
            assertNull(peer.captureEpoch)
            assertFalse(port.recording)
            peer.hangup()
            assertFalse(peer.lost())
        }
        protocol.event(session); protocol.event(started)
        assertFalse(protocol.lost())
        assertFalse(port.recording)
    }

    private fun packet(n:Int) = full.clone().also {
        it[2] = if (n==0) 1 else 0
        java.nio.ByteBuffer.wrap(it).order(java.nio.ByteOrder.LITTLE_ENDIAN).putShort(6,n.toShort()).putInt(8,n*480)
    }

    private class FakeAudio: AudioPort {
        override var head=0
        override fun startTime() = 1000L
        var recordStarts=0
        var recordFailure: Exception?=null
        var recording=false
        var flushes=0
        override fun record(enabled:Boolean) {
            recording=enabled
            if (!enabled) return
            recordStarts++
            recordFailure?.let { throw it }
        }
        override fun flush() { flushes++; head=0 }
        override fun write(bytes:ByteArray, offset:Int)=bytes.size-offset
        override fun play() {}
        override fun pause() { fail("Unexpected pause") }
        override fun volume(value:Float) { fail("Unexpected gain change") }
    }
}
