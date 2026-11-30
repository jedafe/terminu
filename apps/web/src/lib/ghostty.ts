import wasmUrl from 'ghostty-web/ghostty-vt.wasm?url';

let loading: Promise<{
	ghostty: import('ghostty-web').Ghostty;
	Terminal: typeof import('ghostty-web').Terminal;
	FitAddon: typeof import('ghostty-web').FitAddon;
}> | null = null;

// One shared WASM instance serves every pane; Terminal instances are cheap
// views into it. The library itself is dynamically imported so the login and
// shell chrome do not pay the renderer cost before the first terminal mounts.
// A failed load is retried on the next surface mount.
export function loadGhostty() {
	if (!loading) {
		loading = import('ghostty-web')
			.then(async ({ Ghostty, Terminal, FitAddon }) => ({
				ghostty: await Ghostty.load(wasmUrl),
				Terminal,
				FitAddon
			}))
			.catch((err) => {
				loading = null;
				throw err;
			});
	}
	return loading;
}
