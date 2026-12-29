package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAnswerFromAnotherDevice(t *testing.T) {
	for s, want := range map[string]string{
		" http://localhost:53682/?code=a%2Fb&state=x \n":    "code=a%2Fb&state=x",
		"http://127.0.0.1:53682/?state=x&error=denied":      "state=x&error=denied",
		"https://accounts.google.com/o/oauth2/auth?state=x": "",
		"http://localhost:53682/?code=a":                    "",
		"hello":                                             "",
	} {
		if got := answer(s); got != want {
			t.Errorf("%q: %q", s, got)
		}
	}
}

func TestSignInElsewhere(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth" {
			http.Redirect(w, r, "https://cloud.example/sign-in", http.StatusTemporaryRedirect)
			return
		}
		got <- r.URL.RawQuery
	}))
	defer srv.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old }()
	if err := signInElsewhere(srv.URL + "/auth?state=x"); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, "nonsense\nhttp://localhost:53682/?code=abc&state=x\n")
	select {
	case q := <-got:
		if q != "code=abc&state=x" {
			t.Fatal(q)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pasted address never arrived")
	}
}

func TestCheckSum(t *testing.T) {
	d := t.TempDir()
	f, l := filepath.Join(d, "a.tar.gz"), filepath.Join(d, "SHA256SUMS")
	_ = os.WriteFile(f, []byte("abc"), 0o600)
	_ = os.WriteFile(l, []byte("ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad  a.tar.gz\n"), 0o600)
	if err := checkSum(f, l); err != nil {
		t.Error(err)
	}
	_ = os.WriteFile(f, []byte("abd"), 0o600)
	if checkSum(f, l) == nil {
		t.Error("a damaged download was accepted")
	}
}
