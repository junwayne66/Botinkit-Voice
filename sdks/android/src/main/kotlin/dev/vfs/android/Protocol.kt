package dev.vfs.android

import com.google.gson.JsonObject
import com.google.gson.JsonParser
import com.google.gson.JsonPrimitive
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.util.ArrayDeque

internal fun uplink(pcm: ByteArray, epoch: Int, sequence: Long, timeMs: Long): ByteArray {
    require(pcm.size == 640)
    return ByteBuffer.allocate(656).order(ByteOrder.LITTLE_ENDIAN)
        .put(0x11).put(0).put(if (sequence == 0L) 1.toByte() else 0.toByte()).put(0)
        .putShort(epoch.toShort()).putShort(sequence.toShort())
        .putInt((sequence * 320).toInt()).putInt(timeMs.toInt()).put(pcm).array()
}

internal class CaptureFailure(cause: Exception) : RuntimeException(cause)

private fun JsonObject.integer(name: String): Long? =
    (get(name) as? JsonPrimitive)?.takeIf { it.isNumber }?.asString?.toLongOrNull()

private fun JsonObject.string(name: String): String? =
    (get(name) as? JsonPrimitive)?.takeIf { it.isString }?.asString

internal interface AudioPort {
    val head: Int
    fun startTime(): Long?
    fun record(enabled: Boolean)
    fun write(bytes: ByteArray, offset: Int): Int
    fun play()
    fun pause()
    fun volume(value: Float)
    fun flush()
}

internal class Playback(val epoch: Int, val response: String = "", val item: String = "",
                        val turn: String = "", val revision: Int = 0) {
    val answer = StringBuilder()
    var boardShown = false
    private val buffers = ArrayDeque<ByteArray>()
    private var seq = 0
    var samples = 0
        private set
    var played = 0
    var tail = false
    var complete = false
    var playing = false
    var started = false
    var ack = 0
    var lastReport = 0L
    private var frame: ByteArray? = null
    private var offset = 0

    fun receive(packet: ByteArray) {
        require(packet.size in 18..976 && packet.size % 2 == 0)
        val data = ByteBuffer.wrap(packet).order(ByteOrder.LITTLE_ENDIAN)
        require(data.get().toInt() == 0x12 && data.get().toInt() == 0)
        val flags = data.get().toInt()
        require(flags and 0x13.inv() == 0 && data.get().toInt() == 0)
        require(packet.size == 976 || flags and 2 != 0)
        if (data.short.toInt() and 65535 != epoch) return
        val delta = (data.short.toInt() - seq) and 65535
        if (delta >= 32768 || complete) return
        require(delta == 0 && !tail && data.int == samples)
        val size = (packet.size-16)/2
        require(samples - played + size <= 24000 && buffers.size < 50)
        buffers.add(packet.copyOfRange(16,packet.size))
        samples += size
        seq++
        tail = flags and 2 != 0
    }

    fun take(): ByteArray? = buffers.pollFirst()

    fun fill(audio: AudioPort) {
        if (!playing && samples < 1440 && !tail && !complete) return
        // Preserve partial non-blocking writes. Never count written frames as heard.
        while (true) {
            val bytes = frame ?: take()?.also { frame = it } ?: break
            val n = audio.write(bytes, offset)
            check(n >= 0)
            offset += n
            if (offset != bytes.size) break
            frame = null
            offset = 0
        }
        if (!playing && samples > 0) {
            audio.play()
            playing = true
        }
    }
}

internal class Protocol(
    private val conversation: String, private val audio: AudioPort,
    private val send: (String) -> Unit, private val now: () -> Long
) {
    private var session = ""
    private var eventId = 0L
    private var serverSeq = 0L
    private var inputEpoch = -1
    private var lastOutput = -1
    private enum class Phase { HELLO, STARTING, ACTIVE, OFFLINE, RESUMING, SNAPSHOT, READY, CLOSED }
    private var phase = Phase.HELLO
    private val active get() = phase == Phase.ACTIVE
    private var snapshots = false
    private var board = false
    private var policy = "normal"
    private var token = ""
    private var pendingToken = ""
    private var pendingMuted = false
    private var offlineAt = 0L
    private var offlineStop: Playback? = null
    private var snapshot: JsonObject? = null
    private var caption: VoiceUpdate? = null
    private var segment = ""
    private var conflict = false
    private val retiredTurns = ArrayDeque<String>()
    var publish: (VoiceUpdate) -> Unit = {}
    val isMuted get() = muted
    private var muted = false
    private var heartbeat = 0L
    private var missed = 0
    var playback: Playback? = null
        private set
    val captureEpoch get() = if (active && !muted) inputEpoch else null
    val connected get() = active

    private fun emit(type: String, add: JsonObject.() -> Unit = {}) {
        val obj = JsonObject()
        obj.addProperty("type",type)
        obj.addProperty("event_id","c-"+(++eventId))
        obj.addProperty("session_id",session)
        obj.addProperty("conversation_id",conversation)
        obj.addProperty("ts_ms",now())
        obj.add()
        send(obj.toString())
    }

    private fun startStream(reason: String = if (inputEpoch < 0) "start" else "unmute") {
        caption = null
        retiredTurns.clear()
        require(inputEpoch < 65535)
        try {
            audio.record(true)
        } catch (e: Exception) {
            throw CaptureFailure(e)
        }
        inputEpoch++
        emit("input_audio.started") {
            addProperty("epoch",inputEpoch)
            addProperty("first_ts",0)
            addProperty("reason",reason)
        }
    }

    private var lastGap:Long?=null

    fun gap(firstMissing: Long, reason:String) {
        val epoch=captureEpoch ?: return
        emit("input_audio.gap") {
            addProperty("epoch",epoch)
            addProperty("first_ts",firstMissing)
            addProperty("unknown",true)
            addProperty("reason","capture_stall")
        }
        val time=now()
        if (lastGap?.let { time-it < 5000 } == true) {
            publish(VoiceUpdate("gap",epoch=epoch,reason=reason))
            throw CaptureGap(firstMissing,reason)
        }
        lastGap=time
        startStream("restart")
        publish(VoiceUpdate("gap",epoch=inputEpoch,reason=reason))
    }

    fun mute(value: Boolean) {
        if (muted == value) return
        muted = value
        if (!active) return
        if (value) {
            audio.record(false)
            emit("input_audio_mute.commit")
        } else {
            emit("input_audio_unmute.commit")
            startStream()
        }
    }

    private fun handshake(m: JsonObject) {
        val resuming = phase == Phase.RESUMING
        require(phase == Phase.HELLO || resuming)
        require((m["resumed"] == JsonPrimitive(true)) == resuming)
        val caps = m["capabilities"] as? JsonObject ?: throw IllegalArgumentException("Missing capabilities")
        val input = caps["input_audio"] as? JsonObject ?: throw IllegalArgumentException("Missing input audio")
        val output = caps["output_audio"] as? JsonObject ?: throw IllegalArgumentException("Missing output audio")
        require(input["codecs"]?.asJsonArray?.contains(JsonPrimitive("pcm16")) == true &&
            input["sample_rates"]?.asJsonArray?.contains(JsonPrimitive(16000)) == true &&
            input.integer("chunk_period_ms") == 20L)
        require(output["codecs"]?.asJsonArray?.contains(JsonPrimitive("pcm16")) == true &&
            output.integer("sample_rate") == 24000L && output.integer("chunk_period_ms") == 20L)
        require(caps["interaction_modes"]?.asJsonArray?.contains(JsonPrimitive("call")) == true)
        require((caps["required"]?.asJsonArray?.size() ?: 0) == 0)
        require(caps["requires_continuous_uplink"] != JsonPrimitive(true))
        val id = m["session_id"] as? JsonPrimitive
        require(id != null && id.isString && id.asString.isNotBlank())
        val supports = caps.getAsJsonObject("supports")
        val proof = if (supports?.get("session_resume") == JsonPrimitive(true))
            m.string("resume_token").orEmpty() else ""
        val canSnapshot = supports?.get("input_snapshots_v1") == JsonPrimitive(true)
        board = supports?.get("board_markdown") == JsonPrimitive(true)
        if (resuming) {
            require(id.asString == session && m.string("conversation_id") == conversation)
            require(proof.isNotBlank() && (!snapshots || canSnapshot))
            pendingToken = proof
            pendingMuted = m["muted"] == JsonPrimitive(true)
            phase = Phase.SNAPSHOT
            offlineStop?.let { progress(it,"disconnect") }
            return
        }
        session = id.asString
        token = proof
        snapshots = canSnapshot
        phase = Phase.STARTING
        emit("conversation.start") {
            addProperty("trigger","call")
            if (snapshots) addProperty("input_snapshots_v1",true)
            if (board) addProperty("board_format","markdown")
        }
    }

    private fun activate(m: JsonObject, resumed: Boolean) {
        muted = muted || m["muted"] == JsonPrimitive(true)
        policy = m.string("policy") ?: policy
        require(policy == "normal" || policy == "listen_only")
        heartbeat = now()
        missed = 0
        phase = Phase.ACTIVE
        val reason = if (resumed) "resume" else "start"
        if (!muted) startStream(reason) else emit("input_audio_mute.commit")
        publish(VoiceUpdate("ready",epoch=inputEpoch,policy=policy,reason=reason))
    }

    /** Only the cursor survives a broken socket. Never send queued PCM over the new connection. */
    fun lost(): Boolean {
        if (active) {
            offlineAt = now()
            phase = Phase.OFFLINE
            audio.record(false)
            val p = detach()
            offlineStop = p?.takeIf { it.samples > 0 }?.let {
                Playback(it.epoch,it.response,it.item).apply { played = it.played; ack = it.ack }
            }
            if (p != null) stopped(p,"disconnect")
        } else if (phase !in setOf(Phase.RESUMING,Phase.SNAPSHOT,Phase.READY,Phase.OFFLINE)) return false
        phase = Phase.OFFLINE
        pendingToken = ""
        snapshot = null
        return token.isNotBlank() && now()-offlineAt in 0L..30000L
    }

    /** Send as the first control on a freshly authenticated recovery socket. */
    fun resume() {
        val elapsed = now()-offlineAt
        check(phase == Phase.OFFLINE && token.isNotBlank() && elapsed in 0L..30000L)
        phase = Phase.RESUMING
        emit("session.resume") {
            addProperty("resume_token",token)
            addProperty("last_server_event_seq",serverSeq)
            addProperty("outage_ms",elapsed)
            addProperty("outage_source","socket_error")
            addProperty("outage_error_ms",0)
            addProperty("muted",muted)
            addProperty("playback_pending",offlineStop != null)
        }
    }

    private fun sync(m: JsonObject, type: String) {
        if (type != "session.snapshot" && type != "session.ready") return
        require(m.string("session_id") == session && m.string("conversation_id") == conversation)
        if (type == "session.snapshot") {
            require(phase == Phase.SNAPSHOT && m.string("mode") == "call")
            require((m.integer("base_server_event_seq") ?: -1) >= serverSeq)
            snapshot = m
            phase = Phase.READY
        } else if (type == "session.ready") {
            val saved = requireNotNull(snapshot)
            val base = requireNotNull(saved.integer("base_server_event_seq"))
            require(phase == Phase.READY && m.integer("base_server_event_seq") == base)
            // A failed handshake must retry with the original checkpoint, not the proposed one.
            serverSeq = base
            token = pendingToken
            pendingToken = ""
            snapshot = null
            offlineStop = null
            muted = muted || pendingMuted || saved["muted"] == JsonPrimitive(true)
            policy = saved.string("policy") ?: policy
            inputEpoch = maxOf(inputEpoch, (saved.integer("input_epoch") ?: -1).toInt())
            lastOutput = maxOf(lastOutput, (saved.integer("output_epoch") ?: -1).toInt())
            activate(m,true)
        }
    }

    private fun ack() = emit("control.ack") { addProperty("last_server_event_seq",serverSeq) }

    fun event(raw: String) {
        if (phase == Phase.OFFLINE || phase == Phase.CLOSED) return
        val m = JsonParser.parseString(raw).asJsonObject
        val type = m["type"].asString
        if (type=="session.created") { handshake(m); return }
        require(session.isNotEmpty() && (m["session_id"]?.asString ?: session)==session)
        if (m.has("conversation_id") && m.string("conversation_id") != conversation) return
        if (type == "conversation.ended" || type == "session.closed" ||
            (type == "error" && m["fatal"] != JsonPrimitive(false))) error("session ended")
        require(phase != Phase.RESUMING)
        if (phase == Phase.SNAPSHOT || phase == Phase.READY) return sync(m,type)
        if (type == "response.done" || type == "response.output_audio.done") {
            when ((m["status"] as? JsonPrimitive)?.asString) {
                "completed", "failed", "cancelled", "truncated" -> Unit
                else -> throw IllegalArgumentException("Invalid response status")
            }
        }
        val seq = if (m.has("server_event_seq")) requireNotNull(m.integer("server_event_seq")) else null
        if (seq != null) {
            if (seq <= serverSeq) { ack(); return }
            require(seq == serverSeq+1)
            serverSeq = seq
        }
        when(type) {
            "conversation.started" -> if (!active) {
                require(m["conversation_id"].asString==conversation && m["mode"].asString=="call")
                require(phase == Phase.STARTING)
                snapshots = snapshots && m["input_snapshots_v1"] == JsonPrimitive(true)
                activate(m,false)
            }
            "response.created" -> {
                val generation = m.integer("epoch")
                require(active && generation != null && generation in 0..65535)
                val epoch = generation.toInt()
                if (epoch > lastOutput) {
                    stop("flush")
                    val p = Playback(epoch,m["response_id"].asString,m["item_id"].asString,
                        m.string("turn_id").orEmpty(),m.integer("revision")?.toInt() ?: 0)
                    playback = p
                    lastOutput = epoch
                    publish(VoiceUpdate("response",turn=p.turn,revision=p.revision,epoch=epoch,
                        reason=if (m.string("purpose")=="follow_up") "follow_up" else "answer"))
                }
            }
            "session.heartbeat_ack" -> if (m.integer("t") == heartbeat) missed=0
            "conversation.item.input_audio_transcription.delta" -> transcribe(m,false)
            "conversation.item.input_audio_transcription.completed" -> transcribe(m,true)
            "conversation.response_policy" -> if (active && snapshots && m.string("conversation_id")==conversation) {
                val value = m.string("policy")
                if (value == "normal" || value == "listen_only") {
                    policy = value
                    publish(VoiceUpdate("policy",policy=value,turn=m.string("turn_id").orEmpty(),
                        revision=m.integer("revision")?.toInt() ?: 0))
                }
            }
            "error" -> if (snapshots && captureEpoch != null && m.string("code")=="input_gap" &&
                m.integer("input_epoch")==inputEpoch.toLong()) startStream("restart") else updateReply(type,m)
            "response.board.display", "response.output_audio_transcript.delta",
            "output_audio_buffer.clear", "response.cancel", "response.output_audio.done",
            "response.done", "barge_in.decision" -> updateReply(type,m)
        }
        if (seq != null) ack()
    }

    private fun transcribe(m: JsonObject, final: Boolean) {
        if (captureEpoch == null || m.string("conversation_id") != conversation) return
        val text = m.string("text") ?: return
        val turn = m.string("turn_id")?.takeIf { it.isNotBlank() } ?: return
        val rev = m.integer("revision")?.takeIf { it in 0..Int.MAX_VALUE }?.toInt() ?: return
        val id = m.string("segment_id").orEmpty()
        if (snapshots) {
            if (id.isBlank() || m.integer("input_epoch") != inputEpoch.toLong()) return
            if (!final && (m.integer("stable_chars") ?: -1) !in 0..text.codePointCount(0,text.length)) return
        } else {
            val p = playback ?: return
            if (!final || p.complete || p.turn != turn || p.response != m.string("response_id") ||
                p.epoch.toLong() != m.integer("epoch")) return
        }
        val old = caption
        if (old != null && old.turn == turn) {
            if (rev < old.revision || (old.final && !final)) return
            if (rev == old.revision) {
                if (text != old.text || segment != id) conflict = true
                if (conflict || old.final || !final) return
            }
        } else if (old != null) {
            if (turn in retiredTurns) return
            if (retiredTurns.size == 64) retiredTurns.removeFirst()
            retiredTurns.addLast(old.turn)
        }
        conflict = false
        segment = id
        val update = VoiceUpdate("caption",text,turn,rev,inputEpoch,final=final)
        caption = update
        publish(update)
    }

    private fun updateReply(type: String, m: JsonObject) {
        val p = playback ?: return
        if (m["response_id"] != JsonPrimitive(p.response) || m.integer("epoch") != p.epoch.toLong() ||
            (m.has("item_id") && m["item_id"] != JsonPrimitive(p.item))) return
        when(type) {
            "response.done","response.output_audio.done" -> when (m.string("status")) {
                "completed" -> p.complete=true
                "cancelled","truncated" -> stop("interrupt")
                else -> stop("flush")
            }
            "barge_in.decision" -> if (m.string("action")=="stop") stop("interrupt")
            "output_audio_buffer.clear","response.cancel" -> stop("interrupt")
            "response.board.display","response.output_audio_transcript.delta" -> {
                if (p.complete || p.turn.isBlank() || m.string("conversation_id") != conversation ||
                    m.string("item_id") != p.item || m.string("turn_id") != p.turn ||
                    m.integer("revision") != p.revision.toLong()) return
                if (type == "response.board.display") {
                    if (!board || p.boardShown || m.string("format") != "markdown") return
                    val text = m.string("markdown")?.takeIf { it.isNotBlank() } ?: return
                    p.boardShown = true
                    publish(VoiceUpdate("board",text,p.turn,p.revision,p.epoch))
                } else {
                    val delta = m.string("delta") ?: return
                    if (delta.isEmpty() || p.answer.length + delta.length > 16384) return
                    p.answer.append(delta)
                    publish(VoiceUpdate("answer",p.answer.toString(),p.turn,p.revision,p.epoch))
                }
            }
            else -> stop("flush")
        }
    }

    fun media(packet: ByteArray) { playback?.receive(packet) }

    fun interrupt() {
        val p = playback ?: return
        stop("interrupt")
        emit("response.cancel") {
            addProperty("response_id",p.response)
            addProperty("epoch",p.epoch)
            addProperty("reason","button")
        }
    }

    private fun progress(p: Playback, reason: String? = null) {
        emit(if (reason==null) "playback.ack" else "playback.stopped") {
            addProperty("response_id",p.response)
            addProperty("item_id",p.item)
            addProperty("epoch",p.epoch)
            addProperty("method","playback_head")
            addProperty("alignment","estimated")
            addProperty("ack_seq",++p.ack)
            addProperty("played_ms",p.played/24)
            addProperty("position_ms",p.played/24)
            addProperty("buffered_ms",if (reason==null) (p.samples-p.played)/24 else 0)
            if (reason!=null) {
                addProperty("reason",reason)
                addProperty("stop_rx_client_ms",now())
            }
        }
        p.lastReport=now()
    }

    private fun detach(): Playback? {
        val p=playback ?: return null
        playback=null
        if (p.playing) p.played=audio.head.coerceIn(p.played,p.samples)
        audio.flush()
        return p
    }

    private fun stopped(p: Playback, reason: String) =
        publish(VoiceUpdate("stop",turn=p.turn,revision=p.revision,epoch=p.epoch,reason=reason,playedMs=p.played/24))

    private fun stop(reason: String) {
        val p = detach() ?: return
        stopped(p,reason)
        progress(p,reason)
    }

    private fun reportStart(p: Playback) {
        val first=audio.startTime() ?: return
        p.started=true
        emit("playback.started") {
            addProperty("response_id",p.response)
            addProperty("item_id",p.item)
            addProperty("epoch",p.epoch)
            addProperty("client_ts_ms",first)
            addProperty("method","output_timestamp")
            add("error_ms",com.google.gson.JsonNull.INSTANCE)
        }
    }

    fun pump() {
        if (active && now()-heartbeat >= 5000) {
            if (missed >= 2) throw java.net.SocketTimeoutException("VFS heartbeat timeout")
            missed++
            heartbeat = now()
            emit("session.heartbeat") {
                addProperty("t",heartbeat)
                addProperty("last_server_event_seq",serverSeq)
            }
        }
        val p = playback ?: return
        p.fill(audio)
        if (p.playing) p.played=audio.head.coerceIn(p.played,p.samples)
        if (!p.started && p.played>0) reportStart(p)
        if (p.complete && p.played==p.samples) stop("done")
        else if (now()-p.lastReport >= 40) progress(p)
    }

    fun hangup() {
        audio.record(false)
        stop("hangup")
        if (active) emit("conversation.end") { addProperty("reason","hangup") }
        phase = Phase.CLOSED
        token = ""
        pendingToken = ""
        snapshot = null
        offlineStop = null
    }
}
