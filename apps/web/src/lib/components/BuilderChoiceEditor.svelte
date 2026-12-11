<script lang="ts">
	export interface BuilderChoice {
		value: string;
		label: string;
		fragment?: string;
	}

	let { choices = $bindable<BuilderChoice[]>([]) }: { choices?: BuilderChoice[] } = $props();

	function setChoice(index: number, key: keyof BuilderChoice, value: string) {
		choices = choices.map((choice, i) => (i === index ? { ...choice, [key]: value } : choice));
	}
	function removeChoice(index: number) {
		choices = choices.filter((_, i) => i !== index);
	}
	function moveChoice(index: number, delta: -1 | 1) {
		const next = index + delta;
		if (next < 0 || next >= choices.length) return;
		const copy = [...choices];
		[copy[index], copy[next]] = [copy[next], copy[index]];
		choices = copy;
	}
</script>

<div class="choices">
	{#each choices as choice, i}
		<div class="choicecard">
			<div class="choicemain">
				<label>value<input aria-label={`choice ${i + 1} value`} placeholder="machine-value" value={choice.value} oninput={(e) => setChoice(i, 'value', e.currentTarget.value)} /></label>
				<label>display label<input aria-label={`choice ${i + 1} display label`} placeholder="shown to people" value={choice.label} oninput={(e) => setChoice(i, 'label', e.currentTarget.value)} /></label>
				<div class="choicebuttons">
					<button aria-label={`move choice ${i + 1} up`} disabled={i === 0} onclick={() => moveChoice(i, -1)}>↑</button>
					<button aria-label={`move choice ${i + 1} down`} disabled={i === choices.length - 1} onclick={() => moveChoice(i, 1)}>↓</button>
					<button aria-label={`remove choice ${i + 1}`} onclick={() => removeChoice(i)}>✕</button>
				</div>
			</div>
			<label class="fraglabel">custom output fragment <span>optional — use {'{{value}}'}, {'{{label}}'}, or {'{{items}}'} where needed</span>
				<textarea rows="2" value={choice.fragment ?? ''} placeholder="defaults to the display label" oninput={(e) => setChoice(i, 'fragment', e.currentTarget.value)}></textarea>
			</label>
		</div>
	{/each}
	<button class="addchoice" onclick={() => (choices = [...choices, { value: '', label: '', fragment: '' }])}>add choice</button>
</div>

<style>
	.choices{display:grid;gap:8px;margin-top:6px}.choicecard{padding:8px;border:1px solid #172033;border-radius:8px}.choicemain{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr) auto;gap:6px;align-items:end}.choicecard label{display:flex;flex-direction:column;gap:4px;color:#9aabc2;font-size:11px}.choicecard input,.choicecard textarea{box-sizing:border-box;width:100%;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1117;color:#d7e1f0;padding:9px;font:inherit}.choicecard textarea{resize:vertical;line-height:1.35}.choicebuttons{display:flex;gap:3px}.choicebuttons button,.addchoice{min-width:44px;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;font:inherit}.choicebuttons button:disabled{opacity:.35}.fraglabel{margin-top:6px}.fraglabel span{color:#617188}.addchoice{width:100%}
	@media(max-width:560px){.choicemain{grid-template-columns:1fr}.choicebuttons{justify-content:flex-end}}
</style>
