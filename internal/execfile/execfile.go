// Package execfile writes files that a process may exec.
package execfile

import (
	"io"
	"io/fs"
	"os"
	"syscall"
)

const copyBufSize = 64 * 1024

// testHookWhileOpen, when set, runs in open once the file is open for
// writing.
var testHookWhileOpen func()

// testHookCloneFile, when set, runs in place of cloneFile in CopyFile.
var testHookCloneFile func(src, dst string) error

type (
	readerOnly struct{ io.Reader }
	writerOnly struct{ io.Writer }
)

// Write writes data to the file at path as os.WriteFile does, while no fork
// can start. A child forked while the file is open for writing holds the write
// descriptor until the child execs (golang/go#22315), and an exec of the file
// meanwhile fails with ETXTBSY. Git then fails, or for an fsmonitor hook
// retries the hook's v1 protocol, which misreads a v2 answer. Every fork
// takes syscall.ForkLock for writing, so Write holds it for reading.
func Write(path string, data []byte, perm fs.FileMode) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	f, err := open(path, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// CopyFile copies src to dst with permissions perm without exposing an open
// writable descriptor to a forked child (golang/go#22315). On Darwin APFS it
// clones the file in the kernel via clonefile(2) without opening a writable
// descriptor; otherwise it streams src to dst while holding syscall.ForkLock
// for reading.
func CopyFile(dst, src string, perm fs.FileMode) error {
	clone := cloneFile
	if testHookCloneFile != nil {
		clone = testHookCloneFile
	}
	if err := clone(src, dst); err == nil {
		if err := os.Chmod(dst, perm); err != nil {
			_ = os.Remove(dst)
			return err
		}
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	buf := make([]byte, copyBufSize)
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	out, err := open(dst, perm)
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(writerOnly{out}, readerOnly{in}, buf)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}

// open opens path for writing, then runs testHookWhileOpen, so the hook sees
// every lock Write holds from the open on.
func open(path string, perm fs.FileMode) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err == nil && testHookWhileOpen != nil {
		testHookWhileOpen()
	}
	return f, err
}
