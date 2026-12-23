package test

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/North-Lab/cadastre/internal/harness"
)

func TestPasswordTypedAtATerminalIsConfirmedAndNotEchoed(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		first, second string
		succeeds      bool
	}{
		{"typed secret", "typed secret", true},
		{"typed secret", "typed sceret", false},
	} {
		screen, terminal := openTerminal(t)
		command := harness.Command("hash-password")
		var stdout strings.Builder
		command.Stdin, command.Stdout = terminal, &stdout
		stderr, err := command.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		prompts := bufio.NewReader(stderr)
		for _, answer := range []string{test.first, test.second} {
			if _, err := prompts.ReadString(':'); err != nil {
				t.Fatal(err)
			}
			waitForEchoOff(t, terminal)
			fmt.Fprintln(screen, answer)
			if _, err := prompts.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
		}
		prompts.WriteTo(&strings.Builder{})
		err = command.Wait()
		if succeeded := err == nil && strings.HasPrefix(stdout.String(), "$2"); succeeded != test.succeeds {
			t.Errorf("%q then %q: %v, stdout %q", test.first, test.second, err, stdout.String())
		}

		terminal.Close()
		shown := make([]byte, 1024)
		n, _ := screen.Read(shown)
		if strings.Contains(string(shown[:n]), "typed") {
			t.Errorf("the terminal showed %q", shown[:n])
		}
	}
}

func openTerminal(t *testing.T) (screen, terminal *os.File) {
	t.Helper()
	screen, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { screen.Close() })
	if err := unix.IoctlSetPointerInt(int(screen.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(int(screen.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	terminal, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { terminal.Close() })
	return screen, terminal
}

// waitForEchoOff returns once the terminal hides what is typed, which the
// command arranges just after it prints its question.
func waitForEchoOff(t *testing.T, terminal *os.File) {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		state, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
		if err != nil {
			t.Fatal(err)
		}
		if state.Lflag&unix.ECHO == 0 {
			return
		}
		select {
		case <-timeout:
			t.Fatal("the terminal still shows what is typed")
		case <-time.After(time.Millisecond):
		}
	}
}
