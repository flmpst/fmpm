package triggers

import (
	"path/filepath"
	"testing"
)

func TestDefaultTriggersLoadAndOrder(t *testing.T) {
	dir := filepath.Join("..", "..", "triggers")
	all, err := LoadAll(dir)
	if err != nil {
		t.Fatalf("LoadAll(%s): %v", dir, err)
	}
	if len(all) < 12 {
		t.Fatalf("expected at least 12 default triggers, got %d", len(all))
	}

	// Verify sysusers runs before tmpfiles which runs before ldconfig
	matched := Match(all, []string{
		"/usr/lib/libfoo.so.1",
		"/usr/lib/tmpfiles.d/apache.conf",
		"/usr/lib/sysusers.d/apache.conf",
	}, "install")
	if len(matched) != 3 {
		t.Fatalf("expected 3 matched triggers, got %d", len(matched))
	}
	if matched[0].Name != "systemd-sysusers" || matched[1].Name != "systemd-tmpfiles" || matched[2].Name != "ldconfig" {
		t.Fatalf("unexpected trigger order: %s -> %s -> %s", matched[0].Name, matched[1].Name, matched[2].Name)
	}
}
