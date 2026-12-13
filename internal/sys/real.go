package sys

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const maxCaptureBytes = 4 << 20 // 4 MiB cap per stream

// RealHost implements Host against the live Linux OS.
type RealHost struct {
	SysfsRoot string
	ProcRoot  string
	RootDir   string
	Stdout    io.Writer
	Stderr    io.Writer
	Stdin     io.Reader
}

var _ Host = (*RealHost)(nil)

// NewRealHost returns a Host wired to the live Linux machine.
// sysfsRoot and rootDir default to "/sys" and "/" when empty.
func NewRealHost(sysfsRoot, rootDir string) *RealHost {
	if sysfsRoot == "" {
		sysfsRoot = "/sys"
	}
	if rootDir == "" {
		rootDir = "/"
	}
	return &RealHost{
		SysfsRoot: sysfsRoot,
		ProcRoot:  "/proc",
		RootDir:   rootDir,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
		Stdin:     os.Stdin,
	}
}

func (r *RealHost) ReadFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func (r *RealHost) WriteFile(path string, data []byte, perm fs.FileMode) error {
	return os.WriteFile(path, data, perm)
}

func (r *RealHost) AtomicWriteFile(path string, data []byte, perm fs.FileMode) error {
	return AtomicWriteFile(path, data, perm)
}

func (r *RealHost) Stat(path string) (fs.FileInfo, error) {
	return os.Stat(path)
}

func (r *RealHost) Lstat(path string) (fs.FileInfo, error) {
	return os.Lstat(path)
}

func (r *RealHost) Readlink(path string) (string, error) {
	return os.Readlink(path)
}

func (r *RealHost) Symlink(oldname, newname string) error {
	return os.Symlink(oldname, newname)
}

func (r *RealHost) ReadDir(path string) ([]fs.DirEntry, error) {
	return os.ReadDir(path)
}

func (r *RealHost) Glob(pattern string) ([]string, error) {
	return filepath.Glob(pattern)
}

func (r *RealHost) MkdirAll(path string, perm fs.FileMode) error {
	return os.MkdirAll(path, perm)
}

func (r *RealHost) Remove(path string) error {
	return os.Remove(path)
}

func (r *RealHost) RemoveAll(path string) error {
	return os.RemoveAll(path)
}

func (r *RealHost) Rename(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}

func (r *RealHost) Chmod(path string, perm fs.FileMode) error {
	if err := os.Chmod(path, perm); err != nil {
		if shouldIgnoreChmodErr(filepath.Dir(path), err) {
			return nil
		}
		return err
	}
	return nil
}

func (r *RealHost) Realpath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (r *RealHost) Run(ctx context.Context, name string, args ...string) (ExecResult, error) {
	return r.RunWithEnv(ctx, nil, "", name, args...)
}

func (r *RealHost) RunWithEnv(ctx context.Context, env []string, dir string, name string, args ...string) (ExecResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	if dir != "" {
		cmd.Dir = dir
	}
	outBuf := &limitedBuffer{max: maxCaptureBytes}
	errBuf := &limitedBuffer{max: maxCaptureBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	err := cmd.Run()
	res := ExecResult{
		Stdout: outBuf.buf.String(),
		Stderr: errBuf.buf.String(),
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.ExitCode = ee.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, err
	}
	return res, nil
}

func (r *RealHost) RunStreaming(ctx context.Context, name string, args ...string) (int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if r.Stdout != nil {
		cmd.Stdout = r.Stdout
	} else {
		cmd.Stdout = os.Stdout
	}
	if r.Stderr != nil {
		cmd.Stderr = r.Stderr
	} else {
		cmd.Stderr = os.Stderr
	}
	if r.Stdin != nil {
		cmd.Stdin = r.Stdin
	} else {
		cmd.Stdin = os.Stdin
	}
	err := cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), err
		}
		return -1, err
	}
	return 0, nil
}

func (r *RealHost) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func (r *RealHost) Geteuid() int {
	return os.Geteuid()
}

func (r *RealHost) Getenv(key string) string {
	return os.Getenv(key)
}

func (r *RealHost) Hostname() (string, error) {
	return os.Hostname()
}

func (r *RealHost) KernelRelease() (string, error) {
	var uts syscall.Utsname
	if err := syscall.Uname(&uts); err != nil {
		return "", err
	}
	buf := make([]byte, 0, len(uts.Release))
	for _, c := range uts.Release {
		if c == 0 {
			break
		}
		buf = append(buf, byte(c))
	}
	return string(buf), nil
}

func (r *RealHost) BootID() (string, error) {
	return ReadTrimmed(r, r.ProcPath("sys", "kernel", "random", "boot_id"))
}

func (r *RealHost) Cmdline() (string, error) {
	return ReadTrimmed(r, r.ProcPath("cmdline"))
}

func (r *RealHost) Now() time.Time {
	return time.Now()
}

func (r *RealHost) Sleep(d time.Duration) {
	time.Sleep(d)
}

func (r *RealHost) IsTTY(fd int) bool {
	var termios syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&termios)))
	return errno == 0
}

func (r *RealHost) SystemdNotify(state string) error {
	sock := r.Getenv("NOTIFY_SOCKET")
	if sock == "" {
		return nil
	}
	addr := sock
	if strings.HasPrefix(addr, "@") {
		addr = "\x00" + addr[1:]
	}
	conn, err := net.Dial("unixgram", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte(state))
	return err
}

func (r *RealHost) IsUnitActive(ctx context.Context, unit string) (bool, error) {
	_, err := r.Run(ctx, "systemctl", "is-active", "--quiet", unit)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return false, nil
	}
	return false, err
}

func (r *RealHost) IsUnitEnabled(ctx context.Context, unit string) (bool, error) {
	_, err := r.Run(ctx, "systemctl", "is-enabled", "--quiet", unit)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return false, nil
	}
	return false, err
}

func (r *RealHost) SysfsPath(elem ...string) string {
	root := r.SysfsRoot
	if root == "" {
		root = "/sys"
	}
	return filepath.Join(append([]string{root}, elem...)...)
}

func (r *RealHost) ProcPath(elem ...string) string {
	root := r.ProcRoot
	if root == "" {
		root = "/proc"
	}
	return filepath.Join(append([]string{root}, elem...)...)
}

func (r *RealHost) RootPath(elem ...string) string {
	root := r.RootDir
	if root == "" {
		root = "/"
	}
	return filepath.Join(append([]string{root}, elem...)...)
}
