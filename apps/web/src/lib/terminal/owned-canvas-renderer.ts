// Ref: .teos/adr/ADR-008-owned-terminal-renderer.md
// Owned canvas presentation above the Ghostty WASM cell model. This module
// intentionally has no dependency on ghostty-web's Terminal or renderer
// classes; the target is structural so the core bridge can be replaced
// independently.

export interface OwnedCell {
	codepoint: number;
	fg_r: number;
	fg_g: number;
	fg_b: number;
	bg_r: number;
	bg_g: number;
	bg_b: number;
	flags: number;
	width: number;
	hyperlink_id?: number;
	grapheme_len?: number;
}

export interface OwnedSelection {
	startCol: number;
	startRow: number;
	endCol: number;
	endRow: number;
}

export interface OwnedTerminalModel {
	readonly cols: number;
	readonly rows: number;
	getCursor(): { x: number; y: number; visible: boolean };
	getDimensions(): { cols: number; rows: number };
	getLine(row: number): OwnedCell[] | null;
	getScrollbackLine?(offset: number): OwnedCell[] | null;
	getScrollbackLength?(): number;
	getViewportY?(): number;
	getGraphemeString?(row: number, col: number): string;
	getScrollbackGraphemeString?(offset: number, col: number): string;
	getSelection?(): OwnedSelection | null;
	needsFullRedraw?(): boolean;
	isRowDirty?(row: number): boolean;
	clearDirty?(): void;
}

export interface OwnedRendererOptions {
	fontSize?: number;
	fontFamily?: string;
	devicePixelRatio?: number;
	background?: string;
	foreground?: string;
	cursor?: string;
	cursorAccent?: string;
	cursorStyle?: 'block' | 'underline' | 'bar';
	cursorBlink?: boolean;
	selectionBackground?: string;
	selectionForeground?: string;
}

interface Metrics {
	width: number;
	height: number;
	baseline: number;
}

const BOLD = 1;
const ITALIC = 2;
const UNDERLINE = 4;
const STRIKETHROUGH = 8;
const INVERSE = 16;
const INVISIBLE = 32;
const BLINK = 64;
const FAINT = 128;

export class OwnedCanvasRenderer {
	private ctx: CanvasRenderingContext2D;
	private metrics: Metrics;
	private dpr: number;
	private fontSize: number;
	private fontFamily: string;
	private background: string;
	private foreground: string;
	private cursorColor: string;
	private cursorAccent: string;
	private cursorStyle: 'block' | 'underline' | 'bar';
	private cursorBlink: boolean;
	private selectionBackground: string;
	private selectionForeground: string;
	private cursorOn = true;
	private blinkStarted = Date.now();
	private lastViewportY = -1;
	private lastCursor = { x: -1, y: -1, visible: false, on: true };
	private lastSelectionKey = '';
	private lastSelectionRows: Array<[number, number]> = [];

	constructor(
		private canvas: HTMLCanvasElement,
		options: OwnedRendererOptions = {}
	) {
		const ctx = canvas.getContext('2d', { alpha: true });
		if (!ctx) throw new Error('owned renderer: no 2d canvas context');
		this.ctx = ctx;
		this.fontSize = options.fontSize ?? 14;
		this.fontFamily = options.fontFamily ?? 'monospace';
		this.dpr = options.devicePixelRatio ?? 1;
		this.background = options.background ?? '#0a0e14';
		this.foreground = options.foreground ?? '#e6e6e6';
		this.cursorColor = options.cursor ?? '#4cc9f0';
		this.cursorAccent = options.cursorAccent ?? '#0a0e14';
		this.cursorStyle = options.cursorStyle ?? 'block';
		this.cursorBlink = options.cursorBlink ?? true;
		this.selectionBackground = options.selectionBackground ?? '#d4d4d4';
		this.selectionForeground = options.selectionForeground ?? '#1e1e1e';
		this.metrics = this.measure();
	}

	getMetrics() {
		return this.metrics;
	}

	remeasure() {
		this.metrics = this.measure();
	}

	private measure(): Metrics {
		const c = document.createElement('canvas');
		const ctx = c.getContext('2d')!;
		ctx.font = `${this.fontSize}px ${this.fontFamily}`;
		const m = ctx.measureText('M');
		const ascent = m.actualBoundingBoxAscent || this.fontSize * 0.8;
		const descent = m.actualBoundingBoxDescent || this.fontSize * 0.2;
		return {
			width: Math.max(1, Math.ceil(m.width)),
			height: Math.max(1, Math.ceil(ascent + descent) + 2),
			baseline: Math.max(1, Math.ceil(ascent + 1))
		};
	}

	resize(cols: number, rows: number) {
		const cssWidth = Math.max(1, cols * this.metrics.width);
		const cssHeight = Math.max(1, rows * this.metrics.height);
		const width = Math.max(1, Math.round(cssWidth * this.dpr));
		const height = Math.max(1, Math.round(cssHeight * this.dpr));
		this.canvas.style.width = `${cssWidth}px`;
		this.canvas.style.height = `${cssHeight}px`;
		this.canvas.width = width;
		this.canvas.height = height;
		this.ctx.setTransform(width / cssWidth, 0, 0, height / cssHeight, 0, 0);
		this.ctx.textBaseline = 'alphabetic';
		this.ctx.textAlign = 'left';
		this.ctx.fillStyle = this.background;
		this.ctx.fillRect(0, 0, cssWidth, cssHeight);
	}

	private css(r: number, g: number, b: number) {
		return `rgb(${r},${g},${b})`;
	}

	private lineFor(model: OwnedTerminalModel, viewportRow: number, viewportY: number, sb: number) {
		if (viewportY > 0 && viewportRow < viewportY && model.getScrollbackLine) {
			return model.getScrollbackLine(sb - viewportY + viewportRow);
		}
		return model.getLine(viewportRow - viewportY);
	}

	private isSelected(x: number, y: number, selection: OwnedSelection | null) {
		if (!selection) return false;
		const { startCol, startRow, endCol, endRow } = selection;
		if (startRow === endRow) return y === startRow && x >= startCol && x <= endCol;
		if (y === startRow) return x >= startCol;
		if (y === endRow) return x <= endCol;
		return y > startRow && y < endRow;
	}

	private drawLine(
		model: OwnedTerminalModel,
		line: OwnedCell[],
		viewportRow: number,
		screenRow: number,
		selection: OwnedSelection | null,
		scrollbackOffset: number | null
	) {
		const y = viewportRow * this.metrics.height;
		const w = model.cols * this.metrics.width;
		this.ctx.clearRect(0, y, w, this.metrics.height);
		this.ctx.fillStyle = this.background;
		this.ctx.fillRect(0, y, w, this.metrics.height);

		// Backgrounds first: wide/complex glyphs may visually cross a cell edge.
		for (let x = 0; x < line.length; x++) {
			const c = line[x];
			if (!c.width) continue;
			const selected = this.isSelected(x, viewportRow, selection);
			let br = c.bg_r,
				bg = c.bg_g,
				bb = c.bg_b;
			if (c.flags & INVERSE) {
				br = c.fg_r;
				bg = c.fg_g;
				bb = c.fg_b;
			}
			if (selected || br || bg || bb) {
				this.ctx.fillStyle = selected ? this.selectionBackground : this.css(br, bg, bb);
				this.ctx.fillRect(x * this.metrics.width, y, this.metrics.width * c.width, this.metrics.height);
			}
		}

		for (let x = 0; x < line.length; x++) {
			const c = line[x];
			if (!c.width || c.flags & INVISIBLE) continue;
			const selected = this.isSelected(x, viewportRow, selection);
			let fr = c.fg_r,
				fg = c.fg_g,
				fb = c.fg_b;
			if (c.flags & INVERSE) {
				fr = c.bg_r;
				fg = c.bg_g;
				fb = c.bg_b;
			}
			const cx = x * this.metrics.width;
			const cw = this.metrics.width * c.width;
			let style = '';
			if (c.flags & ITALIC) style += 'italic ';
			if (c.flags & BOLD) style += 'bold ';
			this.ctx.font = `${style}${this.fontSize}px ${this.fontFamily}`;
			this.ctx.fillStyle = selected ? this.selectionForeground : this.css(fr, fg, fb);
			if (c.flags & FAINT) this.ctx.globalAlpha = 0.55;
			const text =
				c.grapheme_len && (scrollbackOffset !== null ? model.getScrollbackGraphemeString : model.getGraphemeString)
					? scrollbackOffset !== null
						? model.getScrollbackGraphemeString!(scrollbackOffset, x)
						: model.getGraphemeString!(screenRow, x)
					: String.fromCodePoint(c.codepoint || 32);
			this.ctx.fillText(text, cx, y + this.metrics.baseline);
			this.ctx.globalAlpha = 1;

			if (c.flags & UNDERLINE) {
				const uy = y + this.metrics.baseline + 2;
				this.ctx.strokeStyle = this.ctx.fillStyle;
				this.ctx.lineWidth = 1;
				this.ctx.beginPath();
				this.ctx.moveTo(cx, uy);
				this.ctx.lineTo(cx + cw, uy);
				this.ctx.stroke();
			}
			if (c.flags & STRIKETHROUGH) {
				const sy = y + this.metrics.height / 2;
				this.ctx.strokeStyle = this.ctx.fillStyle;
				this.ctx.lineWidth = 1;
				this.ctx.beginPath();
				this.ctx.moveTo(cx, sy);
				this.ctx.lineTo(cx + cw, sy);
				this.ctx.stroke();
			}
		}
	}

	private drawCursor(model: OwnedTerminalModel, viewportY: number) {
		if (viewportY !== 0) return;
		const cur = model.getCursor();
		if (!cur.visible || !this.cursorOn) return;
		const x = cur.x * this.metrics.width;
		const y = cur.y * this.metrics.height;
		this.ctx.fillStyle = this.cursorColor;
		if (this.cursorStyle === 'underline') {
			const h = Math.max(2, Math.floor(this.metrics.height * 0.15));
			this.ctx.fillRect(x, y + this.metrics.height - h, this.metrics.width, h);
			return;
		}
		if (this.cursorStyle === 'bar') {
			this.ctx.fillRect(x, y, Math.max(2, Math.floor(this.metrics.width * 0.15)), this.metrics.height);
			return;
		}
		this.ctx.fillRect(x, y, this.metrics.width, this.metrics.height);
		const line = model.getLine(cur.y);
		const c = line?.[cur.x];
		if (c?.width) {
			this.ctx.fillStyle = this.cursorAccent;
			this.ctx.font = `${this.fontSize}px ${this.fontFamily}`;
			const text =
				c.grapheme_len && model.getGraphemeString
					? model.getGraphemeString(cur.y, cur.x)
					: String.fromCodePoint(c.codepoint || 32);
			this.ctx.fillText(text, x, y + this.metrics.baseline);
		}
	}

	render(model: OwnedTerminalModel, force = false) {
		this.dpr = window.devicePixelRatio || 1;
		const dims = model.getDimensions();
		const expectedW = Math.max(1, Math.round(dims.cols * this.metrics.width * this.dpr));
		const expectedH = Math.max(1, Math.round(dims.rows * this.metrics.height * this.dpr));
		if (this.canvas.width !== expectedW || this.canvas.height !== expectedH) {
			this.resize(dims.cols, dims.rows);
			force = true;
		}

		const viewportY = Math.max(0, Math.floor(model.getViewportY?.() ?? 0));
		if (viewportY !== this.lastViewportY) {
			this.lastViewportY = viewportY;
			force = true;
		}
		if (model.needsFullRedraw?.()) force = true;
		const cursor = model.getCursor();
		let cursorRows = new Set<number>();
		if (this.cursorBlink) {
			const on = Math.floor((Date.now() - this.blinkStarted) / 530) % 2 === 0;
			if (on !== this.cursorOn) this.cursorOn = on;
		}
		if (
			cursor.x !== this.lastCursor.x ||
			cursor.y !== this.lastCursor.y ||
			cursor.visible !== this.lastCursor.visible ||
			this.cursorOn !== this.lastCursor.on
		) {
			if (this.lastCursor.y >= 0) cursorRows.add(this.lastCursor.y);
			if (cursor.y >= 0) cursorRows.add(cursor.y);
			this.lastCursor = { x: cursor.x, y: cursor.y, visible: cursor.visible, on: this.cursorOn };
		}

		const selection = model.getSelection?.() ?? null;
		const selectionKey = selection
			? `${selection.startCol},${selection.startRow},${selection.endCol},${selection.endRow}`
			: '';
		const selectionRows = new Set<number>();
		const addSelectionRange = (range: [number, number] | null) => {
			if (!range) return;
			for (let y = range[0]; y <= range[1]; y++) selectionRows.add(y);
		};
		if (selectionKey !== this.lastSelectionKey) {
			for (const range of this.lastSelectionRows) addSelectionRange(range);
			addSelectionRange(selection ? [selection.startRow, selection.endRow] : null);
			this.lastSelectionKey = selectionKey;
			this.lastSelectionRows = selection ? [[selection.startRow, selection.endRow]] : [];
		}

		const rows = new Set<number>();
		for (let y = 0; y < dims.rows; y++) {
			const dirty =
				viewportY > 0 ||
				force ||
				cursorRows.has(y) ||
				selectionRows.has(y) ||
				(model.isRowDirty?.(y) ?? true);
			if (!dirty) continue;
			rows.add(y);
			if (y > 0) rows.add(y - 1);
			if (y + 1 < dims.rows) rows.add(y + 1);
		}

		const sb = model.getScrollbackLength?.() ?? 0;
		for (const y of rows) {
			const screenRow = y - viewportY;
			const line = this.lineFor(model, y, viewportY, sb);
			if (line) this.drawLine(model, line, y, screenRow, selection, viewportY > 0 && y < viewportY ? sb - viewportY + y : null);
		}
		this.drawCursor(model, viewportY);
		model.clearDirty?.();
	}
}
