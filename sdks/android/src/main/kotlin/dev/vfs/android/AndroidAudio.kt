package dev.vfs.android

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioAttributes
import android.media.AudioDeviceInfo
import android.media.AudioFocusRequest
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioRecord
import android.media.AudioTimestamp
import android.media.AudioTrack
import android.media.MediaRecorder
import android.media.audiofx.AcousticEchoCanceler
import android.os.Handler
import java.nio.ByteBuffer
import java.nio.ByteOrder

internal fun monoMs() = System.nanoTime()/1_000_000

private const val CAPTURE_LIMIT_MS = 100L

internal class CommunicationRoute<Device>(
    private val id: (Device) -> Int, private val clear: () -> Unit
) {
    var speaker: Device? = null

    fun checkDevices(current: Device?, playing: Boolean, output: Device?) {
        val expected = speaker?.let(id) ?: return
        check(current?.let(id) == expected) { "Communication route changed" }
        if (playing) check(output?.let(id) == expected) { "Playback route changed" }
    }

    fun release() {
        if (speaker == null) return
        speaker = null
        clear()
    }
}

internal interface CapturePort {
    fun record(enabled:Boolean)
    fun poll(epoch:Int):ByteArray?
}

internal class CaptureGap(val firstMissing:Long, val reason:String):RuntimeException()

/** A successful frame re-arms from poll start, not after potentially slow platform calls. */
internal class CaptureClock {
    private var deadline = 0L

    fun arm(now:Long) { deadline=now+CAPTURE_LIMIT_MS }

    fun beforeRead(now:Long, seq:Long) {
        if (now>=deadline) throw CaptureGap((seq*320) and 0xffffffffL,"deadline_before_read")
    }

    fun complete(pollTime:Long, readyTime:Long, captured:Long, seq:Long) {
        if (readyTime>=deadline) throw CaptureGap((seq*320) and 0xffffffffL,"deadline_after_read")
        if (readyTime-captured>CAPTURE_LIMIT_MS) throw CaptureGap((seq*320) and 0xffffffffL,"stale_frame")
        arm(pollTime)
    }
}

/** Single owner on the service's audio thread. Both Android ports are non-blocking. */
internal class AndroidAudio(
    private val context: Context, handler: Handler, private val config: VoiceConfig, onLost: () -> Unit
) : AudioPort, CapturePort {
    private val manager = context.getSystemService(AudioManager::class.java)!!
    private val voice = AudioAttributes.Builder().setUsage(AudioAttributes.USAGE_VOICE_COMMUNICATION)
        .setContentType(AudioAttributes.CONTENT_TYPE_SPEECH).build()
    private val focus = AudioFocusRequest.Builder(AudioManager.AUDIOFOCUS_GAIN_TRANSIENT)
        .setAudioAttributes(voice)
        .setOnAudioFocusChangeListener({ change -> if (change < 0) onLost() },handler).build()
    private val oldMode = manager.mode
    private var focusOwned = false
    private val route = CommunicationRoute(AudioDeviceInfo::getId, manager::clearCommunicationDevice)
    private val speaker get() = route.speaker
    private var mic: AudioDeviceInfo? = null
    private var inPort: AudioRecord? = null
    private var outPort: AudioTrack? = null
    private var aec: AcousticEchoCanceler? = null
    private val pcm = ShortArray(320)
    private var used = 0
    private var seq = 0L
    private var anchor = 0L
    private val clock = CaptureClock()
    private var volume = 1f
    var aecEnabled = false
        private set

    fun acquire() {
        val currentType=manager.communicationDevice?.type
        check(currentType==null || currentType==AudioDeviceInfo.TYPE_BUILTIN_SPEAKER ||
            currentType==AudioDeviceInfo.TYPE_BUILTIN_EARPIECE)
        check(manager.requestAudioFocus(focus) == AudioManager.AUDIOFOCUS_REQUEST_GRANTED)
        focusOwned = true
        manager.mode = AudioManager.MODE_IN_COMMUNICATION
        val target = manager.availableCommunicationDevices.first { it.type == AudioDeviceInfo.TYPE_BUILTIN_SPEAKER }
        mic = manager.getDevices(AudioManager.GET_DEVICES_INPUTS).first { it.type == AudioDeviceInfo.TYPE_BUILTIN_MIC }
        check(manager.setCommunicationDevice(target))
        route.speaker = target
    }

    override fun record(enabled: Boolean) {
        stopCapture()
        if (!enabled) return
        try {
            startCapture()
        } catch (failure: Exception) {
            runCatching { stopCapture() }.exceptionOrNull()?.let(failure::addSuppressed)
            throw failure
        }
    }

    private fun stopCapture() {
        val oldAec = aec
        val oldInput = inPort
        aec = null
        inPort = null
        aecEnabled = false
        pcm.fill(0)
        used = 0
        seq = 0L
        try {
            oldInput?.release()
        } finally {
            oldAec?.release()
        }
    }

    private fun startCapture() {
        check(context.checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED) {
            "Capture permission denied"
        }
        val size = AudioRecord.getMinBufferSize(16000, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        check(size > 0) { "Capture buffer sizing failed (status $size)" }
        val input = AudioRecord.Builder().setAudioSource(MediaRecorder.AudioSource.VOICE_COMMUNICATION)
            .setAudioFormat(format(16000, AudioFormat.CHANNEL_IN_MONO))
            .setBufferSizeInBytes(maxOf(size,3200)).build()
        inPort = input
        check(input.state == AudioRecord.STATE_INITIALIZED) { "Capture initialization failed" }
        check(input.setPreferredDevice(mic)) { "Capture input preference rejected" }
        if (AcousticEchoCanceler.isAvailable()) {
            aec = AcousticEchoCanceler.create(input.audioSessionId)
            aec?.enabled = true
        }
        aecEnabled = aec?.enabled == true
        check(aecEnabled || config.allowWithoutAec) { "Capture echo cancellation unavailable" }
        // A late first read cannot establish when capture started.
        anchor = monoMs()
        input.startRecording()
        check(input.recordingState == AudioRecord.RECORDSTATE_RECORDING) { "Capture did not start" }
        clock.arm(monoMs())
    }

    private fun format(rate: Int, mask: Int) = AudioFormat.Builder().setChannelMask(mask)
        .setEncoding(AudioFormat.ENCODING_PCM_16BIT).setSampleRate(rate).build()

    override fun poll(epoch: Int): ByteArray? {
        val input = inPort ?: return null
        val pollTime = monoMs()
        clock.beforeRead(pollTime,seq)
        check(!manager.isMicrophoneMute) { "Capture microphone muted" }
        val n = input.read(pcm, used, pcm.size - used, AudioRecord.READ_NON_BLOCKING)
        check(n >= 0) { "Capture read failed (status $n)" }
        used += n
        if (used != pcm.size) return null
        check(input.routedDevice?.type == AudioDeviceInfo.TYPE_BUILTIN_MIC) { "Capture input route changed" }
        check(manager.communicationDevice?.id == speaker?.id) { "Communication route changed during capture" }
        check(input.activeRecordingConfiguration?.isClientSilenced != true) { "Capture client silenced" }
        if (seq == 0L) {
            val hardware = AudioTimestamp()
            if (input.getTimestamp(hardware, AudioTimestamp.TIMEBASE_MONOTONIC) == AudioRecord.SUCCESS) {
                anchor = hardware.nanoTime / 1_000_000 - hardware.framePosition / 16
            }
        }
        check(!manager.isMicrophoneMute) { "Capture microphone muted during read" }
        val readyTime = monoMs()
        val captured = anchor + seq * 20
        clock.complete(pollTime,readyTime,captured,seq)
        val bytes = ByteBuffer.allocate(640).order(ByteOrder.LITTLE_ENDIAN)
        bytes.asShortBuffer().put(pcm)
        used=0
        return uplink(bytes.array(),epoch,seq++,captured)
    }

    private fun output(): AudioTrack {
        outPort?.let { return it }
        val size = AudioTrack.getMinBufferSize(24000, AudioFormat.CHANNEL_OUT_MONO, AudioFormat.ENCODING_PCM_16BIT)
        check(size>0)
        val track = AudioTrack.Builder().setAudioAttributes(voice)
            .setAudioFormat(format(24000, AudioFormat.CHANNEL_OUT_MONO))
            .setTransferMode(AudioTrack.MODE_STREAM)
            .setBufferSizeInBytes(maxOf(size,4800)).build()
        outPort=track
        check(track.state==AudioTrack.STATE_INITIALIZED && track.setPreferredDevice(speaker))
        check(track.setVolume(volume)==AudioTrack.SUCCESS)
        return track
    }

    override val head get() = outPort?.playbackHeadPosition ?: 0
    override fun startTime(): Long? {
        val track=outPort ?: return null
        val stamp=AudioTimestamp()
        if (track.underrunCount!=0 || !track.getTimestamp(stamp) || stamp.framePosition<=0L) return null
        return stamp.nanoTime/1_000_000 - stamp.framePosition/24
    }
    override fun write(bytes:ByteArray,offset:Int):Int {
        check(manager.communicationDevice?.id == speaker?.id)
        return output().write(bytes,offset,bytes.size-offset,AudioTrack.WRITE_NON_BLOCKING)
    }
    override fun play() {
        val track=output()
        track.play()
        check(track.routedDevice?.id == speaker?.id)
    }
    override fun pause() { outPort?.pause() }
    override fun volume(value:Float) { volume=value; outPort?.setVolume(value) }

    fun checkRoute() {
        if (speaker == null) return
        val track = outPort
        val playing = track?.playState == AudioTrack.PLAYSTATE_PLAYING
        route.checkDevices(manager.communicationDevice, playing, if (playing) track?.routedDevice else null)
    }
    override fun flush() {
        volume=1f
        val track=outPort ?: return
        outPort=null
        try {
            track.pause()
            track.flush()
        } finally {
            track.release()
        }
    }

    fun release() {
        runCatching { record(false) }
        runCatching { flush() }
        runCatching { route.release() }
        if (focusOwned) {
            focusOwned = false
            runCatching { manager.mode=oldMode }
            manager.abandonAudioFocusRequest(focus)
        }
    }
}
