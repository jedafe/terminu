// Ref: .teos/sections/15-remote-node-daemon.md (Screen snapshot encoding)
// screen-grid.v1 decoder + terminal-byte synthesis for browser-side
// checkpoint repair. The wire layout is the canonical packed grid:
// 4B magic "TNS1", u16 cols/rows/cursorX/cursorY, u8 flags, u8 reserved,
// then per row u8 rowflags + cols x 15B cells (u32 rune, u8 width,
// u32 fg, u32 bg, u16 attrs) — all big-endian.

export interface GridCell {
	rune: number;
	width: number;
	fg: number;
	bg: number;
	attr: number;
}

export interface Grid {
	cols: number;
	rows: number;
	cursorX: number;
	cursorY: number;
	cursorVisible: boolean;
	cells: GridCell[][];
}

const COLOR_DEFAULT = 0xffffffff;
const COLOR_TRUE_TAG = 0x01000000;

const HEADER = 14;
const CELL = 15;

// decodeGrid parses one exact screen-grid.v1 payload. Strict like the
// server-side decoder: a corrupt snapshot is one negative fact, never a
// partially-rendered guess.
export function decodeGrid(buf: ArrayBuffer): Grid {
	const b = new DataView(buf);
	if (b.byteLength < HEADER) throw new Error('screen-grid.v1: truncated header');
	if (
		b.getUint8(0) !== 0x54 || // T
		b.getUint8(1) !== 0x4e || // N
		b.getUint8(2) !== 0x53 || // S
		b.getUint8(3) !== 0x31 // 1
	) {
		throw new Error('screen-grid.v1: bad magic');
	}
	const cols = b.getUint16(4);
	const rows = b.getUint16(6);
	const cursorX = b.getUint16(8);
	const cursorY = b.getUint16(10);
	const flags = b.getUint8(12);
	if (cols === 0 || rows === 0) throw new Error('screen-grid.v1: zero dimensions');
	if (cursorX >= cols || cursorY >= rows) throw new Error('screen-grid.v1: cursor out of grid');
	const want = HEADER + rows * (1 + cols * CELL);
	if (b.byteLength !== want) {
		throw new Error(`screen-grid.v1: size ${b.byteLength} != exact ${want}`);
	}
	const cells: GridCell[][] = [];
	let off = HEADER;
	for (let y = 0; y < rows; y++) {
		off += 1; // row flags — wrap continuation is rendering-irrelevant here
		const row: GridCell[] = [];
		for (let x = 0; x < cols; x++) {
			const rune = b.getUint32(off);
			const width = b.getUint8(off + 4);
			const fg = b.getUint32(off + 5);
			const bg = b.getUint32(off + 9);
			const attr = b.getUint16(off + 13);
			row.push({ rune, width, fg, bg, attr });
			off += CELL;
		}
		cells.push(row);
	}
	return { cols, rows, cursorX, cursorY, cursorVisible: (flags & 1) !== 0, cells };
}

function sgrParams(cell: GridCell): string {
	const p: (number | string)[] = [0];
	if (cell.attr & 1) p.push(1); // bold
	if (cell.attr & 2) p.push(3); // italic
	if (cell.attr & 4) p.push(4); // underline
	if (cell.attr & 8) p.push(5); // blink
	if (cell.attr & 16) p.push(7); // reverse
	for (const [color, base, def] of [
		[cell.fg, 38, 39],
		[cell.bg, 48, 49]
	] as const) {
		if (color === COLOR_DEFAULT) {
			p.push(def);
		} else if (color <= 0xff) {
			p.push(`${base};5;${color}`);
		} else if (color >= COLOR_TRUE_TAG) {
			const rgb = color & 0xffffff;
			p.push(`${base};2;${(rgb >> 16) & 0xff};${(rgb >> 8) & 0xff};${rgb & 0xff}`);
		}
	}
	return p.join(';');
}

const DEFAULTS = { fg: COLOR_DEFAULT, bg: COLOR_DEFAULT, attr: 0 };

function isDefaultBlank(c: GridCell): boolean {
	return c.rune === 0 && c.fg === DEFAULTS.fg && c.bg === DEFAULTS.bg && c.attr === 0;
}

function sameStyle(a: GridCell, b: GridCell): boolean {
	return a.fg === b.fg && a.bg === b.bg && a.attr === b.attr;
}

// safeRune maps control-range codepoints to blank — the synthesis must
// never emit bytes the terminal reads as controls or escapes. Grid cells
// are render output, not an input byte stream.
function safeRune(r: number): string {
	if (r === 0) return ' ';
	if (r < 0x20 || (r >= 0x7f && r <= 0x9f)) return ' ';
	return String.fromCodePoint(r);
}

// synthesizeGrid renders one decoded grid as terminal input bytes:
// absolute-positioned rows with grouped SGR runs, then cursor truth.
// The screen must already be cleared — this paints content, it does
// not reset state. Trailing default-blank cells are elided (the cleared
// screen is already blank) and fully-blank rows paint nothing.
export function synthesizeGrid(g: Grid): Uint8Array {
	let out = '';
	for (let y = 0; y < g.rows; y++) {
		const row = g.cells[y];
		// trailing default blanks need no paint on a cleared screen;
		// wide continuations are never row-final content
		let end = row.length - 1;
		while (end >= 0 && (isDefaultBlank(row[end]) || row[end].width === 0)) end--;
		if (end < 0) continue;
		out += `\x1b[${y + 1};1H`;
		let x = 0;
		let pen: GridCell | null = null;
		while (x <= end) {
			const c = row[x];
			if (c.width === 0) {
				x++;
				continue; // wide continuation — the leading cell painted it
			}
			if (!pen || !sameStyle(pen, c)) {
				out += `\x1b[${sgrParams(c)}m`;
				pen = c;
			}
			out += safeRune(c.rune);
			x++;
		}
	}
	out += g.cursorVisible ? '\x1b[?25h' : '\x1b[?25l';
	out += `\x1b[${g.cursorY + 1};${g.cursorX + 1}H`;
	out += '\x1b[0m';
	return new TextEncoder().encode(out);
}
