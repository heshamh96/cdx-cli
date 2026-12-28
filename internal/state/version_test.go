package state

import (
	"os"
	"strings"
	"testing"
)

func TestOlder(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"0.1.0", "0.2.0", true}, {"0.9.0", "0.10.0", true}, {"v1.0.0", "1.0.0", false}, {"1.2.0", "1.1.9", false}, {"", "0.1.0", true}, {"0.1.0", "dev", false}, {"dev", "9.0.0", false}} {
		if got := Older(c.a, c.b); got != c.want {
			t.Errorf("Older(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// An older copy must not drop what a newer one saved.
func TestUpdateKeepsUnknownFields(t *testing.T) {
	t.Setenv("CDX_HOME", t.TempDir())
	newer := `{"theme":"dark","accounts":[
	 {"name":"a","native":"/x","cacheLimit":9007199254740993,"speed":5,"mirrors":[{"remote":"r","local":"l","filter":"*.tmp"},{"remote":"gone","local":"g","filter":"y"}]},
	 {"name":"b","speed":7}]}`
	if err := os.WriteFile(stateFile(), []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Update(func(s *State) error {
		s.Accounts[0].Native = "" // cleared fields must stay cleared
		s.Accounts[0].Mirrors = s.Accounts[0].Mirrors[:1]
		s.Accounts = append(s.Accounts[:1], &Account{Name: "c"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(stateFile())
	got := string(b)
	for _, want := range []string{`"theme": "dark"`, `"speed": 5`, `"filter": "*.tmp"`, `9007199254740993`, `"name": "c"`} {
		if !strings.Contains(got, want) {
			t.Errorf("lost %s in %s", want, got)
		}
	}
	for _, not := range []string{`"native"`, `"speed": 7`, `"gone"`} {
		if strings.Contains(got, not) {
			t.Errorf("brought back %s in %s", not, got)
		}
	}
}
