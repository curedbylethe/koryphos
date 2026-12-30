package profile

// Inherited lists settings that the harness will choose.
func (s Settings) Inherited() []string {
	fields := []string{}
	harness := s.withHarnessDefaults().Harness
	if oneOf(harness, "codex", "claude") {
		if s.Model == "" {
			fields = append(fields, "model")
		}
		if s.Effort == "" {
			fields = append(fields, "effort")
		}
	}
	if harness == "claude" && s.Sandbox == "" {
		fields = append(fields, "sandbox")
	}
	if oneOf(harness, "opencode", "opencode-native") {
		if s.Model == "" {
			fields = append(fields, "model")
		}
		if s.Effort == "" && modelVariant(s.Model) == "" {
			fields = append(fields, "effort")
		}
		if s.Sandbox == "" {
			fields = append(fields, "sandbox")
		}
	}
	if harness == "codex" {
		if s.Speed == "" {
			fields = append(fields, "speed")
		}
		if s.Account == "" {
			fields = append(fields, "account")
		}
		if s.NativeProfile == "" {
			fields = append(fields, "native_profile")
		}
	}
	return fields
}
