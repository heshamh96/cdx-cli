package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"golang.org/x/term"
)

// headless tells whether nobody could see a window opened here: a server, or a
// login over SSH.
func headless() bool {
	if asJSON { // the app asks
		return false
	}
	if os.Getenv("SSH_CONNECTION") != "" {
		return true
	}
	return runtime.GOOS == "linux" && os.Getenv("DISPLAY")+os.Getenv("WAYLAND_DISPLAY")+os.Getenv("XDG_CURRENT_DESKTOP") == ""
}

// stopTyping gives the terminal back after signInElsewhere.
var stopTyping = func() {}

// signInElsewhere signs in with a browser on any device. The service sends that
// browser to an address on its own computer, where no cdx answers. The address
// holds the answer, so the user brings it here. local is where cdx waits.
func signInElsewhere(local string) error {
	c := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Get(local)
	if err != nil {
		return err
	}
	res.Body.Close()
	there := res.Header.Get("Location")
	if there == "" {
		return errors.New("the sign-in address could not be made")
	}
	at, err := url.Parse(local)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, `
This computer has no screen, so you sign in with the browser of another one.

First, on the computer with the browser, open a second terminal, run this and leave it open:

    %s

1. Open this address in that browser:

%s

2. Choose your account and accept. The last page says that you are signed in, and cdx goes on by itself.

Without that command it works too, but the last page says "This site can't be reached". That is expected: the page's address holds your sign-in. Copy the whole address, paste it here and press Enter. It is not shown here. Don't send it to anyone.

`, tunnel(at.Port()), there)
	read := bufio.NewReader(os.Stdin).ReadString
	line := func() (string, error) { return read('\n') }
	in := int(os.Stdin.Fd())
	if term.IsTerminal(in) {
		// A terminal cuts off long lines by itself (1024 letters on a Mac), and
		// these addresses can be longer.
		old, err := term.MakeRaw(in)
		if err != nil {
			return err
		}
		stopTyping = func() { _ = term.Restore(in, old); fmt.Fprintln(os.Stderr) }
		t := term.NewTerminal(struct {
			io.Reader
			io.Writer
		}{os.Stdin, os.Stderr}, "")
		line = func() (string, error) { return t.ReadPassword("Waiting for the browser. Or paste the address here: ") }
	}
	go func() {
		for {
			s, err := line()
			if err != nil {
				if term.IsTerminal(in) { // Ctrl+C
					stopTyping()
					os.Exit(1)
				}
				return
			}
			if q := answer(s); q != "" {
				fmt.Fprint(os.Stderr, "Got it, signing in.\r\n")
				if res, err := c.Get("http://" + at.Host + "/?" + q); err == nil {
					res.Body.Close()
					return
				}
			}
			if s != "" {
				fmt.Fprint(os.Stderr, "That is not the address of the last page. It starts with http://localhost or http://127.0.0.1 and has code= in it.\r\n")
			}
		}
	}()
	return nil
}

// tunnel is the command that lets the browser's computer reach cdx here.
func tunnel(port string) string {
	who, host, on := os.Getenv("USER"), "this-server", ""
	if c := strings.Fields(os.Getenv("SSH_CONNECTION")); len(c) == 4 {
		host = c[2]
		if c[3] != "22" {
			on = "-p " + c[3] + " "
		}
	}
	if who == "" {
		who = "you"
	}
	return fmt.Sprintf("ssh %s-N -L %s:127.0.0.1:%s %s@%s", on, port, port, who, host)
}

// answer takes the service's answer out of the address of the last page.
func answer(s string) string {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" {
		return ""
	}
	if q := u.Query(); q.Get("state") == "" || q.Get("code") == "" && q.Get("error") == "" {
		return ""
	}
	return u.RawQuery
}
