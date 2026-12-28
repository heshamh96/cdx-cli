package state

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
)

// Version of this program; "dev" for a build that is not a release.
var Version = "dev"

// Older reports whether release a came before release b. An empty a is from
// before versions were reported. Development builds are never compared.
func Older(a, b string) bool {
	if b == "dev" || a == "dev" {
		return false
	}
	x, y := numbers(a), numbers(b)
	for i := range x {
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return false
}

func numbers(v string) (n [3]int) {
	v, _, _ = strings.Cut(strings.TrimPrefix(v, "v"), "-")
	for i, p := range strings.SplitN(v, ".", 3) {
		n[i], _ = strconv.Atoi(p)
	}
	return n
}

type object = map[string]json.RawMessage

// encode writes s, with whatever a newer version put in the old file. The app
// and the command line can be installed together in different versions.
func encode(old []byte, s *State) ([]byte, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var was, now object
	if json.Unmarshal(old, &was) != nil || json.Unmarshal(b, &now) != nil {
		return json.MarshalIndent(s, "", "  ")
	}
	keep(was, now, State{})
	now["accounts"] = match(was["accounts"], now["accounts"], func(was, now object) {
		keep(was, now, Account{})
		now["mirrors"] = match(was["mirrors"], now["mirrors"], func(was, now object) { keep(was, now, Mirror{}) }, "remote", "local")
	}, "name")
	return json.MarshalIndent(now, "", "  ")
}

// keep copies the fields that known does not have.
func keep(was, now object, known any) {
	t := reflect.TypeOf(known)
	mine := map[string]bool{}
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		mine[name] = true
	}
	for k, v := range was {
		if !mine[k] {
			now[k] = v
		}
	}
}

// match calls fn for each pair of entries that agree on the given fields.
func match(was, now json.RawMessage, fn func(was, now object), by ...string) json.RawMessage {
	var a, b []object
	if json.Unmarshal(was, &a) != nil || json.Unmarshal(now, &b) != nil || b == nil {
		return now
	}
	id := func(o object) (s string) {
		for _, k := range by {
			s += string(o[k]) + "\n"
		}
		return s
	}
	for _, n := range b {
		for _, w := range a {
			if id(w) == id(n) {
				fn(w, n)
			}
		}
	}
	out, err := json.Marshal(b)
	if err != nil {
		return now
	}
	return out
}
