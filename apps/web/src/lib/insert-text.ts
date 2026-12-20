// Ref: .teos/adr/ADR-015-insert-no-enter.md — operator-legible denial
// vocabulary for the insert-no-enter invocation. Shared by every insert
// surface (cheat sheet, prompt-card compose) so the same evidence truth
// reads the same everywhere.

export interface InsertOutcome {
	outcome: 'applied' | 'denied';
	context?: string;
	reason?: string;
}

export function insertDenialText(reason: string): string {
	switch (reason) {
		case 'opt_in_off': return 'insert is disabled on this deployment';
		case 'unsupported_target': return 'insert is not available for this session target';
		case 'alt_screen_active': return 'a full-screen application owns the terminal';
		case 'hidden_input': return 'input is hidden (password-style prompt)';
		case 'foreground_not_shell': return 'the foreground program is not a shell line editor';
		case 'immediate_key_context': return 'the foreground reads keys immediately — insertion is unsafe';
		case 'evidence_unavailable': return 'the input path or context evidence is unavailable';
		case 'classification_busy': return 'another insert is still being classified';
		case 'composer_opt_in_off': return 'agent-composer insertion is disabled on this deployment';
		case 'payload_empty': return 'nothing to insert';
		case 'payload_too_large': return 'the text is too long to insert';
		case 'payload_control_bytes': return 'the text contains control bytes';
		case 'payload_invalid_utf8': return 'the text is not valid UTF-8';
		case 'payload_nonprintable': return 'the text contains invisible or visually deceptive Unicode characters';
		case 'payload_too_large_for_context': return 'the text is longer than the terminal line-input buffer can hold';
		case 'unknown_session': return 'the node no longer owns this session — retry in a moment';
		default: return 'insertion denied';
	}
}
