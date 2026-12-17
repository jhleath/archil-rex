package dashboard

import (
	"time"

	"golang.org/x/sys/unix"
)

// readKeys waits up to d for input and returns the keys typed, with arrows,
// enter, escape, backspace and ctrl+letter named.
func readKeys(fd int, d time.Duration) []string {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, int(d/time.Millisecond))
	if err != nil || n == 0 {
		return nil
	}
	buf := make([]byte, 256)
	m, err := unix.Read(fd, buf)
	if err != nil || m == 0 {
		time.Sleep(d) // no terminal: just keep drawing
		return nil
	}
	in := buf[:m]
	var keys []string
	for len(in) > 0 {
		switch {
		case len(in) >= 3 && in[0] == 0x1b && (in[1] == '[' || in[1] == 'O'):
			switch in[2] {
			case 'A':
				keys = append(keys, "up")
			case 'B':
				keys = append(keys, "down")
			}
			// Skip the rest of the sequence.
			j := 2
			for j < len(in) && !(in[j] >= 0x40 && in[j] <= 0x7e) {
				j++
			}
			in = in[min(j+1, len(in)):]
		case in[0] == 0x1b:
			keys = append(keys, "esc")
			in = in[1:]
		case in[0] == '\r' || in[0] == '\n':
			keys = append(keys, "enter")
			in = in[1:]
		case in[0] == '\t':
			keys = append(keys, "tab")
			in = in[1:]
		case in[0] == 0x7f || in[0] == 0x08:
			keys = append(keys, "backspace")
			in = in[1:]
		case in[0] >= 0x01 && in[0] <= 0x1a:
			keys = append(keys, "ctrl+"+string(rune('a'+in[0]-1)))
			in = in[1:]
		case in[0] < 0x20:
			in = in[1:]
		default:
			r := []rune(string(in))
			keys = append(keys, string(r[0]))
			in = in[len(string(r[0])):]
		}
	}
	return keys
}
