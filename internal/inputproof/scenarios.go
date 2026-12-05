package inputproof

// Built-in scenarios encode how to reach proofable startup prompts without
// credentials. They intentionally proof unauthenticated prompts only: the
// harness HOME/XDG directories are isolated, and proof artifacts must never
// depend on or disclose operator secrets.
func builtinScenarios() map[string]Scenario {
	return map[string]Scenario{
		"devin-trust-no-exit": {
			Name: "devin-trust-no-exit",
			Tool: "devin",
			Prompt: PromptSelector{
				Kind:          "option",
				TitleContains: "trust the authors",
			},
			Option: OptionSelector{Index: 1, LabelContains: "no"},
			Expect: Expectation{Exit: true, ExitCode: intPtr(0), TimeoutMS: 6000},
			// The first draw can wait out terminal-feature fallback timers
			// even though the harness answers cursor/color queries.
			TimeoutMS: 20000,
		},
		"devin-login-token-option": {
			Name: "devin-login-token-option",
			Tool: "devin",
			Setup: []SetupStep{
				{
					WaitPrompt: &PromptSelector{Kind: "option", TitleContains: "trust the authors"},
					Send:       "\r", // accept the default trust answer only to reach login
				},
			},
			Prompt: PromptSelector{
				Kind:          "option",
				TitleContains: "how would you like to log in",
			},
			Option: OptionSelector{Index: 1, LabelContains: "paste a token manually"},
			Expect: Expectation{
				TextContains: "Paste the code from the sign-in page",
				PromptGone:   true,
				TimeoutMS:    8000,
			},
			TimeoutMS: 20000,
		},
	}
}

func intPtr(v int) *int { return &v }

// Builtin returns one named scenario.
func Builtin(name string) (Scenario, bool) {
	sc, ok := builtinScenarios()[name]
	return sc, ok
}

// BuiltinNames lists the stable scenario names for CLI help.
func BuiltinNames() []string {
	return []string{"devin-login-token-option", "devin-trust-no-exit"}
}
