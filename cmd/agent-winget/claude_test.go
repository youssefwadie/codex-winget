package main

import "testing"

func TestChangelogSection(t *testing.T) {
	t.Parallel()

	changelog := "# Changelog\r\n\r\n## 2.1.319\r\n\r\n- Added a\r\n- Fixed b\r\n\r\n## 2.1.318\n\n- Fixed c\n\n## 2.1.31\n\n- Old\n"
	tests := []struct {
		version string
		want    string
		ok      bool
	}{
		{version: "2.1.319", want: "\n- Added a\n- Fixed b\n", ok: true},
		{version: "2.1.318", want: "\n- Fixed c\n", ok: true},
		{version: "2.1.31", want: "\n- Old\n", ok: true},
		{version: "2.1.3", ok: false},
	}
	for _, tt := range tests {
		got, ok := changelogSection(changelog, tt.version)
		if ok != tt.ok || got != tt.want {
			t.Errorf("changelogSection(%q) = %q, %v, want %q, %v", tt.version, got, ok, tt.want, tt.ok)
		}
	}
}

func TestResolveClaudeVersionPinned(t *testing.T) {
	t.Parallel()

	for input, want := range map[string]string{
		"2.1.317":        "2.1.317",
		"v2.1.317":       "2.1.317",
		"2.2.0-beta.1":   "2.2.0-beta.1",
		"2.2.0-rc-1.dev": "2.2.0-rc-1.dev",
	} {
		got, err := resolveClaudeVersion(input, "latest")
		if err != nil || got != want {
			t.Errorf("resolveClaudeVersion(%q) = %q, %v, want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"2.1", "stable", "2.1.317/../x", "2.1.317-", "2.1.317 "} {
		if got, err := resolveClaudeVersion(input, "latest"); err == nil {
			t.Errorf("resolveClaudeVersion(%q) = %q, want an error", input, got)
		}
	}
}
