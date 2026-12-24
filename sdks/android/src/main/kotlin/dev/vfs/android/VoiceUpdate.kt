package dev.vfs.android

/** Current UI snapshot, never a transcript to append. Caption epochs are input epochs;
 * response, answer, board and stop use output epochs. Board text is for literal display only. */
data class VoiceUpdate(
    val type: String,
    val text: String = "",
    val turn: String = "",
    val revision: Int = 0,
    val epoch: Int = -1,
    val policy: String = "",
    val reason: String = "",
    val final: Boolean = false,
    val playedMs: Int = 0,
    val level: Int = 0
)
