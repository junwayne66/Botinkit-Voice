package dev.vfs.android

import org.junit.Assert.*
import org.junit.Test

class AudioRouteTest {
    @Test fun routeSwitchFailsEvenWithoutActivePlayback() {
        var released = 0
        val route = CommunicationRoute<Int>({ it }) { released++ }
        route.checkDevices(null, playing=false, output=null)
        route.speaker = 7
        route.checkDevices(7, playing=false, output=null)
        val error = assertThrows(IllegalStateException::class.java) {
            route.checkDevices(8, playing=false, output=null)
        }
        assertEquals(VoiceState.AUDIO_FAILURE, failureState(error))
        route.release()
        route.release()
        assertEquals(1,released)
        assertNull(route.speaker)
    }

    @Test fun activePlaybackAlsoRequiresTheSelectedOutputDevice() {
        val route = CommunicationRoute<Int>({ it }) {}
        route.speaker = 7
        route.checkDevices(7, playing=true, output=7)
        assertThrows(IllegalStateException::class.java) {
            route.checkDevices(7, playing=true, output=8)
        }
    }

    @Test fun disconnectedRouteReleasesLocalStateEvenIfSystemClearFails() {
        var clearAttempts = 0
        val clearError = IllegalStateException("Synthetic system route clear failure")
        val route = CommunicationRoute<Int>({ it }) {
            clearAttempts++
            throw clearError
        }
        route.speaker = 7

        val routeError = assertThrows(IllegalStateException::class.java) {
            route.checkDevices(null, playing = true, output = 7)
        }
        assertEquals(VoiceState.AUDIO_FAILURE, failureState(routeError))
        assertSame(clearError, assertThrows(IllegalStateException::class.java) { route.release() })
        assertNull(route.speaker)

        route.release()
        assertEquals(1, clearAttempts)
    }
}
