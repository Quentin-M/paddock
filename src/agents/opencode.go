package agents

// opencode runs vanilla: its own config, models and logins in its own XDG dirs.
type opencode struct{ Base }

func init() { Register(opencode{}) }

func (opencode) Spec() Spec {
	return Spec{
		Name: "opencode", Flags: []string{"--opencode", "--oc"}, Bin: "opencode",
		Write: []string{"~/.config/opencode", "~/.local/share/opencode", "~/.local/state/opencode", "~/.cache/opencode"},
		Hosts: []string{"opencode.ai", "models.dev", "api.anthropic.com", "api.openai.com"},
	}
}
