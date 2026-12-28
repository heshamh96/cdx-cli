package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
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
