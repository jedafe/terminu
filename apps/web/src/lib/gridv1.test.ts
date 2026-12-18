import { describe, expect, it } from 'bun:test';
import { decodeGrid, synthesizeGrid } from './gridv1';

// encode mirrors the canonical wire layout — test-side producer so the
// decoder is verified against the documented format, not against itself.
function encode(g: {
	cols: number;
	rows: number;
	cursorX: number;
	cursorY: number;
	cursorVisible: boolean;
	cells: { rune: number; width: number; fg: number; bg: number; attr: number }[][];
}): ArrayBuffer {
	const cellBytes = 15;
	const out = new Uint8Array(14 + g.rows * (1 + g.cols * cellBytes));
	const dv = new DataView(out.buffer);
	out[0] = 0x54; // T
	out[1] = 0x4e; // N
	out[2] = 0x53; // S
	out[3] = 0x31; // 1
	dv.setUint16(4, g.cols);
	dv.setUint16(6, g.rows);
	dv.setUint16(8, g.cursorX);
	dv.setUint16(10, g.cursorY);
	dv.setUint8(12, g.cursorVisible ? 1 : 0);
	let off = 14;
	for (let y = 0; y < g.rows; y++) {
		off += 1;
		for (let x = 0; x < g.cols; x++) {
			const c = g.cells[y][x];
			dv.setUint32(off, c.rune);
			dv.setUint8(off + 4, c.width);
			dv.setUint32(off + 5, c.fg);
			dv.setUint32(off + 9, c.bg);
			dv.setUint16(off + 13, c.attr);
			off += cellBytes;
		}
	}
	return out.buffer;
}

const DEF = 0xffffffff;

function blankRow(cols: number) {
	return Array.from({ length: cols }, () => ({ rune: 0, width: 1, fg: DEF, bg: DEF, attr: 0 }));
}

describe('decodeGrid', () => {
	it('round-trips dimensions, cursor, and cells', () => {
		const cells = [blankRow(4), blankRow(4)];
		cells[0][0] = { rune: 0x68, width: 1, fg: 2, bg: DEF, attr: 1 }; // h, palette 2, bold
		cells[1][3] = { rune: 0x21, width: 1, fg: DEF, bg: 0x01000000 | 0x102030, attr: 0 };
		const g = decodeGrid(encode({ cols: 4, rows: 2, cursorX: 1, cursorY: 1, cursorVisible: true, cells }));
		expect(g.cols).toBe(4);
		expect(g.rows).toBe(2);
		expect(g.cursorX).toBe(1);
		expect(g.cursorY).toBe(1);
		expect(g.cursorVisible).toBe(true);
		expect(g.cells[0][0].rune).toBe(0x68);
		expect(g.cells[0][0].attr).toBe(1);
		expect(g.cells[1][3].bg).toBe(0x01102030);
	});

	it('rejects bad magic, truncation, and size mismatch', () => {
		const cells = [blankRow(2)];
		const good = encode({ cols: 2, rows: 1, cursorX: 0, cursorY: 0, cursorVisible: false, cells });
		expect(() => decodeGrid(good.slice(0, 5))).toThrow();
		const bad = new Uint8Array(good.slice(0));
		bad[0] = 0x58;
		expect(() => decodeGrid(bad.buffer)).toThrow();
		const big = new Uint8Array(good.byteLength + 1);
		big.set(new Uint8Array(good));
		expect(() => decodeGrid(big.buffer)).toThrow();
	});
});

describe('synthesizeGrid', () => {
	it('paints content rows with absolute positions and groups styling', () => {
		const cells = [blankRow(5), blankRow(5)];
		cells[0][0] = { rune: 0x68, width: 1, fg: DEF, bg: DEF, attr: 0 }; // h
		cells[0][1] = { rune: 0x69, width: 1, fg: DEF, bg: DEF, attr: 0 }; // i
		const out = new TextDecoder().decode(
			synthesizeGrid(decodeGrid(encode({ cols: 5, rows: 2, cursorX: 2, cursorY: 0, cursorVisible: true, cells })))
		);
		expect(out).toContain('\x1b[1;1H');
		expect(out).toContain('hi');
		// row 2 is fully blank — nothing painted for it
		expect(out).not.toContain('\x1b[2;1H');
		// cursor truth + final reset
		expect(out).toContain('\x1b[?25h');
		expect(out).toContain('\x1b[1;3H');
		expect(out.endsWith('\x1b[0m')).toBe(true);
	});

	it('never emits control-range runes into the terminal', () => {
		const cells = [blankRow(3)];
		cells[0][0] = { rune: 0x1b, width: 1, fg: DEF, bg: DEF, attr: 0 }; // ESC as content — must blank
		cells[0][1] = { rune: 0x07, width: 1, fg: DEF, bg: DEF, attr: 0 };
		const out = new TextDecoder().decode(
			synthesizeGrid(decodeGrid(encode({ cols: 3, rows: 1, cursorX: 0, cursorY: 0, cursorVisible: true, cells })))
		);
		// the only ESC bytes are the synthesis's own CSI/escape sequences
		const stripped = out.replace(/\x1b\[[0-9;?]*[A-Za-z]/g, '');
		expect(stripped).not.toContain('\x1b');
		expect(stripped).not.toContain('\x07');
	});

	it('renders wide glyphs once and skips continuation cells', () => {
		const cells = [blankRow(4)];
		cells[4 - 4][0] = { rune: 0x4e16, width: 2, fg: DEF, bg: DEF, attr: 0 }; //  wide
		cells[0][1] = { rune: 0, width: 0, fg: DEF, bg: DEF, attr: 0 }; // continuation
		cells[0][2] = { rune: 0x78, width: 1, fg: DEF, bg: DEF, attr: 0 }; // x
		const out = new TextDecoder().decode(
			synthesizeGrid(decodeGrid(encode({ cols: 4, rows: 1, cursorX: 0, cursorY: 0, cursorVisible: true, cells })))
		);
		expect(out).toContain('\u4e16x');
		expect(out.match(/\u4e16/g)?.length).toBe(1);
	});

	it('emits palette and truecolor SGR forms', () => {
		const cells = [blankRow(2)];
		cells[0][0] = { rune: 0x61, width: 1, fg: 1, bg: 0x01000000 | 0xff0000, attr: 0 };
		const out = new TextDecoder().decode(
			synthesizeGrid(decodeGrid(encode({ cols: 2, rows: 1, cursorX: 0, cursorY: 0, cursorVisible: false, cells })))
		);
		expect(out).toContain('38;5;1');
		expect(out).toContain('48;2;255;0;0');
		expect(out).toContain('\x1b[?25l');
	});
});
