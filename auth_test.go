package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/lib/oauthutil"
)

func TestFetchEmail(t *testing.T) {
	for body, want := range map[string]string{
		`{"user":{"emailAddress":"You@Gmail.com"}}`:                    "you@gmail.com",
		`{"mail":"me@work.com","userPrincipalName":"x@y.onmicrosoft"}`: "me@work.com",
		`{"mail":null,"userPrincipalName":"me@outlook.com"}`:           "me@outlook.com",
		`{}`: "",
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.WriteHeader(401)
			}
			_, _ = w.Write([]byte(body))
		}))
		got, err := fetchEmail(context.Background(), s.URL, "tok")
		s.Close()
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%s: got %q, %v", body, got, err)
		}
	}
}

func TestDriveFolder(t *testing.T) {
	t.Setenv("HOME", "/h")
	for _, c := range [][4]string{
		{"", "a@gmail.com", "Gdrive", "/h/cdx-a@gmail.com-Gdrive"},
		{"", "a@b.com", "onedrive", "/h/cdx-a@b.com-onedrive"},
		{"", "../x", "Gdrive", "/h/cdx-.._x-Gdrive"},
		{"/d/Work", "a@b.com", "Gdrive", "/d/cdx-Work"},
		{"/d/cdx-Work", "a@b.com", "Gdrive", "/d/cdx-Work"},
	} {
		if got, err := driveFolder(c[0], c[1], c[2]); err != nil || filepath.ToSlash(got) != c[3] {
			t.Errorf("%v: got %q, %v", c, got, err)
		}
	}
}

func TestTheBrowserStillGetsAnAnswer(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{{nil, "You're signed in"}, {errors.New("no"), "Sign-in didn't finish"}} {
		rclone, err := net.Listen("tcp", "127.0.0.1:53682")
		if err != nil {
			t.Skip("the port is in use:", err)
		}
		finish := answerLate()
		time.Sleep(20 * time.Millisecond)
		rclone.Close()
		time.Sleep(20 * time.Millisecond)
		got := make(chan string, 1)
		go func() { // asks while the sign-in is still going on
			res, err := http.Get(oauthutil.RedirectURL + "?code=x&state=y")
			if err != nil {
				got <- err.Error()
				return
			}
			defer res.Body.Close()
			b, _ := io.ReadAll(res.Body)
			got <- string(b)
		}()
		time.Sleep(200 * time.Millisecond)
		finish(c.err)
		if b := <-got; !strings.Contains(b, c.want) {
			t.Errorf("%v: %.200s", c.err, b)
		}
	}
}
