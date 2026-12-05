package inputproof

// Built-in scenarios encode how to reach proofable startup prompts without
// credentials. They intentionally proof unauthenticated prompts only: the
// harness HOME/XDG directories are isolated, and proof artifacts must never
// depend on or disclose operator secrets.
func builtinScenarios() map[string]Scenario {
	return map[string]Scenario{
		"devin-login-token-option": {
			Name: "devin-login-token-option",
			Tool: "devin",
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

// Builtin returns one named scenario.
func Builtin(name string) (Scenario, bool) {
	sc, ok := builtinScenarios()[name]
	return sc, ok
}

// BuiltinNames lists the stable scenario names for CLI help.
func BuiltinNames() []string {
	return []string{"devin-login-token-option"}
}
