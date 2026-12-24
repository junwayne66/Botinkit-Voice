package dev.vfs.android

import android.Manifest
import android.app.Activity
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.content.pm.ServiceInfo
import android.os.Handler
import android.os.HandlerThread
import android.os.IBinder
import android.os.Looper
import android.os.Process
import java.io.IOException
import java.util.UUID
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicReference
import okhttp3.OkHttpClient
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import okio.ByteString.Companion.toByteString

enum class VoiceState { CONNECTING, LISTENING, AEC_UNAVAILABLE, MUTED, CLOSED, AUDIO_FAILURE, CONNECTION_FAILURE }

internal fun failureState(cause: Exception, receiving: Boolean = false): VoiceState = when {
    cause is CaptureFailure -> VoiceState.AUDIO_FAILURE
    receiving || cause is IOException -> VoiceState.CONNECTION_FAILURE
    else -> VoiceState.AUDIO_FAILURE
}

/** One process-local call. Never serialize credentials into an Intent or keep an Activity. */
object VoiceCalls {
    internal class Request(
        val config: VoiceConfig, val state: (VoiceState)->Unit,
        val update: (VoiceUpdate)->Unit, val debugCapture: ((CapturePort) -> CapturePort)? = null
    ) {
        val id: String = UUID.randomUUID().toString()
        @Volatile var muted=false
        @Volatile var ended=false
        @Volatile var dispatch: ((String)->Unit)? = null
    }
    internal val current = AtomicReference<Request?>()

    /** Invoke only from a visible Activity's explicit call action, after RECORD_AUDIO grant. */
    fun start(activity: Activity, config: VoiceConfig, onState: (VoiceState)->Unit = {}) =
        start(activity,config,{},onState)

    fun start(activity:Activity, config:VoiceConfig, onUpdate:(VoiceUpdate)->Unit, onState:(VoiceState)->Unit) =
        open(activity,Request(config,onState,onUpdate))

    internal fun open(activity:Activity, request:Request) {
        check(activity.hasWindowFocus() && !activity.isFinishing && !activity.isDestroyed)
        check(activity.checkSelfPermission(Manifest.permission.RECORD_AUDIO)==PackageManager.PERMISSION_GRANTED)
        check(current.compareAndSet(null,request)) { "Voice call already active" }
        try {
            activity.startForegroundService(Intent(activity,VoiceService::class.java)
                .setAction("start").putExtra("id",request.id))
        } catch (e: Exception) {
            current.compareAndSet(request,null)
            throw e
        }
    }

    fun setMuted(value: Boolean) {
        current.get()?.let {
            it.muted=value
            it.dispatch?.invoke(if (value) "mute" else "unmute")
        }
    }
    fun interrupt() { current.get()?.dispatch?.invoke("interrupt") }
    fun hangup() {
        current.get()?.let {
            it.ended=true
            it.dispatch?.invoke("hangup")
        }
    }
}

class VoiceService : Service() {
    private val main=Handler(Looper.getMainLooper())
    private val worker=HandlerThread("vfs-call",Process.THREAD_PRIORITY_AUDIO)
    private lateinit var loop: Handler
    private var request: VoiceCalls.Request?=null
    private var engine: Engine?=null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        worker.start()
        loop=Handler(worker.looper)
        getSystemService(NotificationManager::class.java)!!.createNotificationChannel(
            NotificationChannel(CHANNEL,"语音通话",NotificationManager.IMPORTANCE_LOW))
    }

    private fun notice(req: VoiceCalls.Request): Notification {
        fun button(action:String,text:String): Notification.Action {
            val intent=Intent(this,VoiceService::class.java).setAction(action).putExtra("id",req.id)
            val pi=PendingIntent.getService(this,0,intent,
                PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
            return Notification.Action.Builder(null,text,pi).build()
        }
        return Notification.Builder(this,CHANNEL)
            .setSmallIcon(android.R.drawable.ic_btn_speak_now)
            .setContentTitle(if(req.muted) "语音通话 · 已闭麦" else "语音通话 · 麦克风已启用")
            .setContentText("语音仅发送至配置的通话服务")
            .setOngoing(true).setOnlyAlertOnce(true)
            .addAction(if(req.muted) button("unmute","开麦") else button("mute","闭麦"))
            .addAction(button("hangup","挂断")).build()
    }

    override fun onStartCommand(intent: Intent?, flags:Int, startId:Int):Int {
        val req=VoiceCalls.current.get()
        if (req==null || req.id != intent?.getStringExtra("id")) {
            if (request==null) stopSelf(startId)
            return START_NOT_STICKY
        }
        when (intent.action) {
            "start" -> if (request==null) {
                request=req
                try {
                    check(checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED)
                    startForeground(NOTICE,notice(req),ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE)
                    val call=Engine(this,loop,req) { status ->
                        main.post {
                            if (request===req) {
                                if (status in terminal) {
                                    detach(req)
                                    stopForeground(STOP_FOREGROUND_REMOVE)
                                    stopSelf()
                                } else if (status==VoiceState.MUTED || status==VoiceState.LISTENING) {
                                    val nm=getSystemService(NotificationManager::class.java)!!
                                    if (nm.areNotificationsEnabled()) nm.notify(NOTICE,notice(req))
                                }
                                req.state(status)
                            }
                        }
                    }
                    engine=call
                    loop.post { call.connect() }
                    req.dispatch={ action -> loop.post { call.command(action) } }
                    if (req.ended) req.dispatch?.invoke("hangup")
                } catch (_: RuntimeException) {
                    detach(req)
                    stopSelf()
                    req.state(VoiceState.AUDIO_FAILURE)
                }
            }
            "mute" -> VoiceCalls.setMuted(true)
            "unmute" -> VoiceCalls.setMuted(false)
            "hangup" -> VoiceCalls.hangup()
        }
        return START_NOT_STICKY
    }

    private fun detach(req:VoiceCalls.Request) {
        req.dispatch=null
        VoiceCalls.current.compareAndSet(req,null)
        request=null
    }

    override fun onDestroy() {
        request?.let { it.ended=true; detach(it); it.state(VoiceState.CLOSED) }
        loop.post { engine?.finish(VoiceState.CLOSED); worker.quitSafely() }
        super.onDestroy()
    }

    private companion object {
        const val CHANNEL="dev.vfs.voice"
        const val NOTICE=8417
        val terminal=setOf(VoiceState.AUDIO_FAILURE,VoiceState.CONNECTION_FAILURE,VoiceState.CLOSED)
    }
}

private class Engine(
    context: Context, private val loop: Handler, private val req: VoiceCalls.Request,
    private val report: (VoiceState)->Unit
) : WebSocketListener() {
    private val audio=AndroidAudio(context,loop,req.config) { finish(VoiceState.AUDIO_FAILURE) }
    private val main=Handler(Looper.getMainLooper())
    private fun notifyUpdate(update:VoiceUpdate) {
        main.post { if (VoiceCalls.current.get()===req) req.update(update) }
    }
    private val capture=req.debugCapture?.invoke(audio) ?: audio
    private val port=object : AudioPort by audio {
        override fun record(enabled:Boolean) = capture.record(enabled)
    }
    private val protocol=Protocol(req.id,port,::sendControl,::monoMs).apply { publish=::notifyUpdate }
    private var recovering=false
    private var detached:WebSocket?=null
    private var lastLevel=0L
    private var reportedEpoch = -1
    private lateinit var ws: WebSocket
    private var client: OkHttpClient?=null
    @Volatile private var closed=false
    private var acquired=false
    private var deadline=monoMs()+15000
    private val pending=AtomicInteger()

    fun connect() {
        if (req.ended) return finish(VoiceState.CLOSED)
        try {
            report(VoiceState.CONNECTING)
            val transport=req.config.client()
            client=transport
            ws=transport.newWebSocket(req.config.request(),this)
            loop.post(tick)
        } catch (_:Exception) { finish(VoiceState.CONNECTION_FAILURE) }
    }

    private fun poll(epoch:Int):ByteArray? = try {
        capture.poll(epoch)
    } catch (gap:CaptureGap) {
        // Do not turn delayed capture into silence. Repeated stalls fail closed.
        if (!req.muted && !req.ended) {
            protocol.gap(gap.firstMissing,gap.reason)
            reportAudio()
        }
        null
    }

    private val tick=object: Runnable {
        override fun run() {
            if (closed) return
            if (req.ended) return finish(VoiceState.CLOSED)
            if (!protocol.connected && monoMs()>deadline) return finish(VoiceState.CONNECTION_FAILURE)
            try {
                if (protocol.connected) audio.checkRoute()
                if (!req.muted) protocol.captureEpoch?.let { epoch ->
                    val data=poll(epoch)
                    if (data!=null && !req.muted && !req.ended) {
                        if (monoMs()-lastLevel>=100) {
                            lastLevel=monoMs()
                            var peak=0
                            for (i in 16 until data.size step 2) {
                                val sample=(data[i].toInt() and 255) or (data[i+1].toInt() shl 8)
                                peak=maxOf(peak,kotlin.math.abs(sample))
                            }
                            notifyUpdate(VoiceUpdate("level",epoch=epoch,level=minOf(100,peak/120)))
                        }
                        if (ws.queueSize()>=5*656 || !ws.send(data.toByteString()))
                            return finish(VoiceState.CONNECTION_FAILURE)
                    }
                }
                if(protocol.connected) protocol.pump()
                protocol.playback?.let {
                    if (it.played>0 && reportedEpoch != it.epoch) {
                        reportedEpoch=it.epoch
                        notifyUpdate(VoiceUpdate("playing",epoch=it.epoch))
                    }
                }
                loop.postDelayed(this,8)
            } catch (e:Exception) { failed(e) }
        }
    }

    fun command(action:String) {
        if (closed) return
        try {
            when(action) {
                "drop" -> if(req.debugCapture!=null) ws.cancel()
                "hangup" -> finish(VoiceState.CLOSED)
                "interrupt" -> protocol.interrupt()
                "mute","unmute" -> {
                    protocol.mute(action=="mute")
                    if (protocol.connected) reportAudio()
                }
            }
        } catch (e:Exception) { failed(e) }
    }

    private fun reportAudio() {
        if (!req.muted && !audio.aecEnabled) report(VoiceState.AEC_UNAVAILABLE)
        report(if(req.muted) VoiceState.MUTED else VoiceState.LISTENING)
    }

    private fun sendControl(message:String) {
        if (ws.queueSize() >= 65536 || !ws.send(message)) throw IOException("VFS control unavailable")
    }

    private fun failed(e:Exception, receiving:Boolean=false) {
        val cause=(e as? CaptureFailure)?.cause ?: e
        val site=cause.stackTrace.firstOrNull { it.className.startsWith("dev.vfs.android.") }
        notifyUpdate(VoiceUpdate("failure",reason=cause.javaClass.simpleName+"@"+site?.fileName+"#"+site?.lineNumber))
        finish(failureState(e,receiving),drainGap=e is CaptureGap)
    }

    private fun receive(socket:WebSocket,block: ()->Unit) {
        if (closed) return
        val count=pending.incrementAndGet()
        if (count>64) {
            if (count==65) fail(socket)
            return
        }
        loop.post {
            pending.decrementAndGet()
            if (!closed && !req.ended && ws===socket && socket!==detached) try { block() }
                catch (e:Exception) { failed(e, receiving=true) }
        }
    }

    override fun onOpen(webSocket:WebSocket,response:Response) {
        receive(webSocket) {
            if (response.header("Sec-WebSocket-Protocol")!="vfs.v1") return@receive finish(VoiceState.CONNECTION_FAILURE)
            if (recovering) {
                protocol.mute(req.muted)
                protocol.resume()
            }
        }
    }

    override fun onMessage(webSocket:WebSocket,text:String) {
        if (text.length>65536) return fail(webSocket)
        receive(webSocket) {
            val before=protocol.connected
            if (!before) protocol.mute(req.muted)
            protocol.event(text)
            if (!acquired) {
                try { audio.acquire() } catch (_:Exception) {
                    finish(VoiceState.AUDIO_FAILURE)
                    return@receive
                }
                acquired=true
            }
            if (!before && protocol.connected) {
                recovering=false
                req.muted=protocol.isMuted
                reportAudio()
            }
        }
    }
    override fun onMessage(webSocket:WebSocket,bytes:ByteString) {
        if (bytes.size>976) return fail(webSocket)
        receive(webSocket) { protocol.media(bytes.toByteArray()) }
    }
    override fun onClosing(webSocket:WebSocket,code:Int,reason:String) = fail(webSocket)
    override fun onFailure(webSocket:WebSocket,t:Throwable,response:Response?) {
        if(closed) return
        loop.postAtFrontOfQueue {
            if(closed || ws!==webSocket || req.ended) return@postAtFrontOfQueue
            val issue=req.config.recoveryTicket
            try {
                if(issue==null || recovering || !protocol.lost()) return@postAtFrontOfQueue finish(VoiceState.CONNECTION_FAILURE)
                detached=webSocket
                recovering=true
                report(VoiceState.CONNECTING)
                deadline=monoMs()+15000
                val transport=checkNotNull(client)
                transport.dispatcher.executorService.execute {
                    val ticket=runCatching(issue).getOrNull()
                    loop.post {
                        if (closed || req.ended) return@post
                        if (ticket.isNullOrBlank()) return@post finish(VoiceState.CONNECTION_FAILURE)
                        try { ws=transport.newWebSocket(req.config.request(ticket),this) }
                        catch (e:Exception) { failed(e,true) }
                    }
                }
            } catch (e:Exception) { failed(e,true) }
        }
    }
    private fun fail(socket:WebSocket) {
        if (!closed) loop.postAtFrontOfQueue { if(ws===socket && socket!==detached) finish(VoiceState.CONNECTION_FAILURE) }
    }

    fun finish(state: VoiceState, drainGap: Boolean = false) {
        if (closed) return
        closed=true
        loop.removeCallbacks(tick)
        if (state==VoiceState.CLOSED && ::ws.isInitialized) runCatching { protocol.hangup() }
        runCatching { audio.release() }
        if (::ws.isInitialized) {
            // Let the final input_audio.gap leave the queue before closing a stalled capture.
            val closing=when {
                drainGap -> ws.close(1000,"capture_stall")
                state==VoiceState.CLOSED -> ws.close(1000,"hangup")
                else -> false
            }
            if (!closing) ws.cancel()
        }
        client?.dispatcher?.executorService?.shutdown()
        client?.connectionPool?.evictAll()
        client=null
        report(state)
    }
}
