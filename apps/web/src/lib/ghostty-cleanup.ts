// ghostty-web 0.4.0-next.25 corrupts its shared WASM allocator when a
// terminal is freed after wide/grapheme cells have occupied either screen
// (coder/ghostty-web#141). The CLI-visible state is irrelevant while the
// surface is being destroyed, so first enter the alternate screen, clear
// both scrollback and screen there, leave it, then clear the normal screen.
// Re-entering is deliberate: an application may already have exited the
// alternate screen, whose contents the core still owns internally.
export const GHOSTTY_DISPOSE_CLEANUP =
	'\x1b[?1049h\x1b[3J\x1b[2J\x1b[H\x1b[?1049l\x1b[3J\x1b[2J\x1b[H';
