package migrate

import "testing"

func TestLoad_EmbeddedMigrationsParseAndOrder(t *testing.T) {
	migrations, err := Load()
	if err != nil {
		t.Fatalf("Load: unexpected error: %v", err)
	}
	if len(migrations) < 2 {
		t.Fatalf("Load: expected at least 2 migrations, got %d", len(migrations))
	}

	for i := 1; i < len(migrations); i++ {
		if migrations[i-1].Version >= migrations[i].Version {
			t.Errorf("migrations not strictly ascending: %d then %d",
				migrations[i-1].Version, migrations[i].Version)
		}
	}

	for _, m := range migrations {
		if m.Up == "" {
			t.Errorf("migration %d_%s has empty up SQL", m.Version, m.Name)
		}
		if m.Down == "" {
			t.Errorf("migration %d_%s has empty down SQL", m.Version, m.Name)
		}
	}

	// The outbox migration must be present (ADR-0011).
	var hasOutbox bool
	for _, m := range migrations {
		if m.Name == "outbox" {
			hasOutbox = true
		}
	}
	if !hasOutbox {
		t.Error("expected an 'outbox' migration")
	}
}

func TestParseName(t *testing.T) {
	tests := []struct {
		file    string
		version int
		label   string
		dir     string
		wantErr bool
	}{
		{"0001_extensions.up.sql", 1, "extensions", "up", false},
		{"0002_outbox.down.sql", 2, "outbox", "down", false},
		{"0010_some_long_name.up.sql", 10, "some_long_name", "up", false},
		{"bad.sql", 0, "", "", true},
		{"0001_x.sideways.sql", 0, "", "", true},
		{"x_y.up.sql", 0, "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			v, label, dir, err := parseName(tt.file)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseName(%q): expected error", tt.file)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseName(%q): unexpected error: %v", tt.file, err)
			}
			if v != tt.version || label != tt.label || dir != tt.dir {
				t.Errorf("parseName(%q) = (%d,%q,%q), want (%d,%q,%q)",
					tt.file, v, label, dir, tt.version, tt.label, tt.dir)
			}
		})
	}
}
