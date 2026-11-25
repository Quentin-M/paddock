package sandbox

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

func ioctl(fd, request uintptr, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, request, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

func isTerminal(f *os.File) bool {
	var t syscall.Termios
	return ioctl(f.Fd(), getTermios, unsafe.Pointer(&t)) == nil
}

// confirm reads one key. Signals are off while it waits, so Ctrl-C is a "no" and the terminal
// never stays in raw mode.
func confirm(prompt string) bool {
	fmt.Fprint(os.Stderr, prompt)
	fd := os.Stdin.Fd()
	var saved syscall.Termios
	if ioctl(fd, getTermios, unsafe.Pointer(&saved)) != nil {
		return false
	}
	raw := saved
	raw.Lflag &^= syscall.ICANON | syscall.ECHO | syscall.ISIG
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 1, 0
	if ioctl(fd, setTermios, unsafe.Pointer(&raw)) != nil {
		return false
	}
	key := make([]byte, 1)
	n, _ := syscall.Read(int(fd), key)
	ioctl(fd, setTermios, unsafe.Pointer(&saved))
	yes := n == 1 && (key[0] == 'y' || key[0] == 'Y')
	if yes {
		fmt.Fprintln(os.Stderr, "y")
	} else {
		fmt.Fprintln(os.Stderr, "n")
	}
	return yes
}
