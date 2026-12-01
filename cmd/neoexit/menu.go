package main

// "neoexit" typed alone in a terminal opens the menu (the same arrow-key
// menu as the installer): status, restart, start/stop, panel login,
// logs, update, install/repair, uninstall. Each is also a command of its
// own. Without a terminal (scripts, install.sh) it prints usage.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"neoexit/internal/config"
	"neoexit/internal/update"
)

const (
	cOK   = "\033[38;5;78m"
	cAcc  = "\033[38;5;221m"
	cErr  = "\033[38;5;203m"
	cDim  = "\033[2m"
	cBold = "\033[1m"
	c0    = "\033[0m"
)

const banner = `   _  __            ____       _  __
  / |/ /___  ___   / __/__ __ (_)/ /_
 /    // -_)/ _ \ / _/  \ \ // // __/
/_/|_/ \__/ \___//___/ /_\_\/_/ \__/`

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func serviceActive() bool {
	return exec.Command("systemctl", "is-active", "--quiet", "neoexit").Run() == nil
}

func serviceInstalled() bool {
	_, err := os.Stat(unitPath)
	return err == nil
}

func needRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("run as root (sudo neoexit ...)")
	}
	return nil
}

// localClient talks to the running service over its unix socket.
func localClient(sock string, timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
}

// setLogin sets the panel password (pass, or a random one when empty) and,
// when given, the user name. A running service is asked to do it over its
// local API, so the password it checks changes at once (and its lockout
// after wrong passwords is lifted); otherwise the settings file is
// changed. Either way the file is read back to be sure it took.
func setLogin(cfgPath, sock, user, pass string, plain bool) error {
	if err := needRoot(); err != nil && serviceInstalled() {
		return err
	}
	if pass != "" && (len(pass) < 4 || strings.ContainsAny(pass, " \t\r\n")) {
		return errors.New("the password needs at least 4 characters and no spaces")
	}
	random := pass == ""
	if random {
		pass = config.RandomString(14)
	}
	gotUser, gotPass, err := setLoginLive(sock, user, pass)
	switch {
	case err == nil:
		pass = gotPass // a service older than 1.5.1 picks a random one itself
	case serviceActive():
		// Running but its API does not answer: stop it around the change,
		// or it would keep the old password and write it back.
		if out, err := exec.Command("systemctl", "stop", "neoexit").CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl stop: %v %s", err, out)
		}
		err = setLoginFile(cfgPath, user, pass)
		if out, serr := exec.Command("systemctl", "start", "neoexit").CombinedOutput(); serr != nil && err == nil {
			err = fmt.Errorf("systemctl start: %v %s", serr, out)
		}
		if err != nil {
			return err
		}
	default:
		if err := setLoginFile(cfgPath, user, pass); err != nil {
			return err
		}
	}
	s, err := config.Open(cfgPath)
	if err != nil {
		return err
	}
	c := s.Get()
	if gotUser != "" && gotUser != c.Panel.User || !c.Panel.CheckPassword(c.Panel.User, pass) {
		return errors.New("the new password did not stick; run: neoexit restart, then try again")
	}
	fmt.Printf("%s✓%s panel password set\n", cOK, c0)
	printLogin(c, pass, plain)
	if random {
		fmt.Printf("%sKeep it: only its hash is stored. Choose your own with: neoexit password NEW%s\n\n", cDim, c0)
	}
	return nil
}

func setLoginLive(sock, user, pass string) (string, string, error) {
	body, _ := json.Marshal(map[string]string{"user": user, "pass": pass})
	resp, err := localClient(sock, 5*time.Second).Post("http://neoexit/v1/panel/password", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	var out struct{ User, Password, Error string }
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK || out.Password == "" {
		return "", "", fmt.Errorf("service: %s %s", resp.Status, out.Error)
	}
	return out.User, out.Password, nil
}

func setLoginFile(cfgPath, user, pass string) error {
	s, err := config.Open(cfgPath)
	if err != nil {
		return err
	}
	return s.SetLogin(user, pass)
}

// serviceDo runs "systemctl restart|start|stop neoexit".
func serviceDo(action string) error {
	if err := needRoot(); err != nil {
		return err
	}
	if !serviceInstalled() {
		return errors.New("NeoExit is not installed as a service (neoexit install)")
	}
	if out, err := exec.Command("systemctl", action, "neoexit").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl %s: %v %s", action, err, out)
	}
	if action == "stop" {
		fmt.Printf("%s✓%s service stopped\n", cOK, c0)
		return nil
	}
	time.Sleep(1500 * time.Millisecond)
	if !serviceActive() {
		return errors.New("the service did not stay up; see: neoexit logs")
	}
	done := map[string]string{"restart": "restarted", "start": "started"}[action]
	fmt.Printf("%s✓%s service %s\n", cOK, c0, done)
	return nil
}

func showLogs(n int) error {
	cmd := exec.Command("journalctl", "-u", "neoexit", "-n", fmt.Sprint(n), "--no-pager")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// updateNow installs the latest release and restarts the service.
func updateNow() error {
	if err := needRoot(); err != nil {
		return err
	}
	fmt.Printf("%s›%s checking for a new version (this is %s)\n", cAcc, c0, version)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	u := &update.Updater{Current: version}
	tag, err := u.Now(ctx)
	if err != nil {
		return err
	}
	if tag == "" {
		fmt.Printf("%s✓%s already the latest (%s)\n", cOK, c0, u.Status().Latest)
		return nil
	}
	fmt.Printf("%s✓%s installed %s (checksum verified)\n", cOK, c0, tag)
	if serviceInstalled() {
		if out, err := exec.Command("systemctl", "restart", "neoexit").CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl restart: %v %s", err, out)
		}
		fmt.Printf("%s✓%s service restarted\n", cOK, c0)
	}
	return nil
}

// --- the menu ---------------------------------------------------------

type item struct{ label, hint string }

// term reads keys from the terminal, raw (one key at a time, no echo)
// while a menu is up and line by line for questions.
type term struct {
	in    *bufio.Reader
	saved string
	raw   bool
}

func stty(args ...string) *exec.Cmd {
	c := exec.Command("stty", args...)
	c.Stdin = os.Stdin
	return c
}

func (t *term) rawOn() bool {
	if t.saved == "" {
		out, err := stty("-g").Output()
		if err != nil {
			return false
		}
		t.saved = strings.TrimSpace(string(out))
	}
	if stty("-echo", "-icanon", "min", "1", "time", "0").Run() != nil {
		return false
	}
	t.raw = true
	fmt.Print("\033[?25l")
	return true
}

func (t *term) rawOff() {
	if t.raw {
		stty(t.saved).Run()
		fmt.Print("\033[?25h")
		t.raw = false
	}
}

func (t *term) line(q string) string {
	t.rawOff()
	fmt.Print(q)
	s, err := t.in.ReadString('\n')
	if err != nil && s == "" {
		fmt.Println()
		os.Exit(0)
	}
	return strings.TrimSpace(s)
}

func (t *term) yes(q string) bool {
	a := strings.ToLower(t.line(fmt.Sprintf("  %s?%s %s %s[y/N]%s ", cAcc, c0, q, cDim, c0)))
	return a == "y" || a == "yes"
}

// key returns "up", "down", "enter", "back" or a digit.
func (t *term) key() string {
	b, err := t.in.ReadByte()
	if err != nil {
		return "back"
	}
	switch b {
	case '\r', '\n', ' ':
		return "enter"
	case 'k':
		return "up"
	case 'j':
		return "down"
	case 'q', 'Q':
		return "back"
	case 0x1b:
		if t.in.Buffered() == 0 {
			return "" // lone Esc, or an arrow key split by a slow link: ignore
		}
		b1, _ := t.in.ReadByte()
		if b1 != '[' && b1 != 'O' || t.in.Buffered() == 0 {
			return ""
		}
		switch b2, _ := t.in.ReadByte(); b2 {
		case 'A':
			return "up"
		case 'B':
			return "down"
		case 'C':
			return "enter"
		case 'D':
			return "back"
		}
		return ""
	}
	if b >= '0' && b <= '9' {
		return string(b)
	}
	return ""
}

// choose shows the items and returns 1..n, or 0 to leave.
func (t *term) choose(items []item, sel int) int {
	n := len(items)
	if !t.rawOn() { // no stty: a numbered list
		for i, it := range items {
			fmt.Printf("  %d) %s\n", i+1, it.label)
		}
		fmt.Print("  0) Exit\n\n")
		a := t.line("  Choose: ")
		for i := range items {
			if a == fmt.Sprint(i+1) {
				return i + 1
			}
		}
		return 0
	}
	defer t.rawOff()
	lw := 0
	for _, it := range items {
		lw = max(lw, utf8.RuneCountInString(it.label))
	}
	first := true
	draw := func() {
		if !first {
			fmt.Printf("\033[%dA", n+2)
		}
		first = false
		for i, it := range items {
			pad := strings.Repeat(" ", lw-utf8.RuneCountInString(it.label))
			hint := ""
			if it.hint != "" {
				hint = "  " + cDim + it.hint + c0
			}
			if i == sel {
				fmt.Printf("\033[2K %s❯ %d %s%s%s%s%s\n", cAcc, i+1, c0+cBold, it.label, c0, pad, hint)
			} else {
				fmt.Printf("\033[2K   %s%d%s %s%s%s\n", cDim, i+1, c0, it.label, pad, hint)
			}
		}
		fmt.Printf("\033[2K\n\033[2K %s↑↓ move · Enter select · 1-%d pick · q exit%s\n", cDim, n, c0)
	}
	draw()
	for {
		switch k := t.key(); k {
		case "up":
			sel = (sel - 1 + n) % n
		case "down":
			sel = (sel + 1) % n
		case "enter":
			return sel + 1
		case "back", "0":
			return 0
		case "":
		default:
			if d := int(k[0] - '0'); d >= 1 && d <= n {
				sel = d - 1
				draw()
				return d
			}
		}
		draw()
	}
}

func menu(dir, sock string, plain bool) {
	cfgPath := filepath.Join(dir, "config.json")
	t := &term{in: bufio.NewReader(os.Stdin)}
	// Ctrl+C: give the terminal back before leaving.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		t.rawOff()
		fmt.Println()
		os.Exit(130)
	}()
	defer t.rawOff()

	if os.Geteuid() != 0 {
		fmt.Printf("\n%s! not root: most of this needs sudo (sudo neoexit)%s\n", cErr, c0)
	}
	sel := 0
	for {
		installed, active := serviceInstalled(), serviceActive()
		state := cErr + "not installed" + c0
		if installed {
			state = cErr + "stopped" + c0
			if active {
				state = cOK + "running" + c0
			}
		}
		fmt.Printf("\n%s%s%s\n %s◆ NeoExit%s %s%s%s   %s   %sneoproject.dev%s\n %s%s%s\n\n",
			cAcc, banner, c0, cAcc, c0, cDim, version, c0, state, cDim, c0, cDim, strings.Repeat("─", 56), c0)
		startStop := item{"Start the service", "systemctl start neoexit"}
		if active {
			startStop = item{"Stop the service", "systemctl stop neoexit"}
		}
		items := []item{
			{"Status", "exits and AI services, as the service sees them"},
			{"Restart the service", "neoexit restart"},
			startStop,
			{"Panel address", "address, user name and proxy port"},
			{"Panel login", "set a new password (and user name)"},
			{"Logs", "the service's last 80 log lines"},
			{"Update", "install the latest release"},
			{"Install / repair", "set up the service again; settings are kept"},
			{"Uninstall", "remove NeoExit from this server"},
		}
		c := t.choose(items, sel)
		if c == 0 {
			fmt.Println()
			return
		}
		sel = c - 1
		fmt.Printf("\n %s%s%s\n\n", cBold, items[sel].label, c0)
		var err error
		switch c {
		case 1:
			if !active {
				err = errors.New("the service is not running")
			} else {
				status(sock)
			}
		case 2:
			err = serviceDo("restart")
		case 3:
			if active {
				err = serviceDo("stop")
			} else {
				err = serviceDo("start")
			}
		case 4:
			var s *config.Store
			if s, err = config.Open(cfgPath); err == nil {
				printLogin(s.Get(), "", plain)
			}
		case 5:
			cur := "admin"
			if s, oerr := config.Open(cfgPath); oerr == nil {
				cur = s.Get().Panel.User
			}
			u := t.line(fmt.Sprintf("  %s?%s User name %s[%s]%s ", cAcc, c0, cDim, cur, c0))
			p := t.line(fmt.Sprintf("  %s?%s New password %s(empty = a random one)%s ", cAcc, c0, cDim, c0))
			fmt.Println()
			err = setLogin(cfgPath, sock, u, p, plain)
		case 6:
			err = showLogs(80)
		case 7:
			err = updateNow()
		case 8:
			err = install(dir, "", false)
		case 9:
			if t.yes("Remove NeoExit from this server?") {
				keep := t.yes("Keep the settings (exits, password) for a later install?")
				if err = uninstall(dir, keep); err == nil {
					return
				}
			}
		}
		if err != nil {
			fmt.Printf("%s✗ %v%s\n", cErr, err, c0)
		}
		t.line(fmt.Sprintf("\n  %sPress Enter to go back%s", cDim, c0))
	}
}
