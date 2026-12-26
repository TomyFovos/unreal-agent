package permission

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// ShellRememberKey identifies the exact invocation used by startShellProcess.
// Only the native executor supplies all of these fields. A CLI's command
// preview alone is insufficient, even when it happens to look identical.
func ShellRememberKey(shell, directory, command string) string {
	if !completeSubject(command) || !filepath.IsAbs(shell) || !filepath.IsAbs(directory) ||
		filepath.Clean(shell) != shell || filepath.Clean(directory) != directory {
		return ""
	}
	binary, err := os.Stat(shell)
	if err != nil || !binary.Mode().IsRegular() || binary.Mode().Perm()&0111 == 0 {
		return ""
	}
	dir, err := os.Stat(directory)
	if err != nil || !dir.IsDir() {
		return ""
	}
	// Account for inherited variables (including PATH and shell startup
	// overrides). As in the executor, Dir determines the command's PWD.
	// No process is started and no environment values leave this function.
	cmd := exec.Command(shell, "-c", command)
	cmd.Dir = directory
	env := cmd.Environ()
	slices.Sort(env)
	return operationDigest("shell-v1", shell, fileID(binary), binary.ModTime().UTC().String(),
		directory, fileID(dir), "-c", command, strings.Join(env, "\x00"))
}

// FileRememberKey is scoped to one executor, one action and one absolute
// file name in a particular directory. Native writes atomically replace the
// file's inode, so anchor the name to the directory, not the old revision.
// The executor still enforces its own policy and revision preconditions.
func FileRememberKey(executor, action, path string) string {
	if executor == "" || action != "write" && action != "edit" ||
		!completeSubject(path) || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ""
	}
	parent := filepath.Dir(path)
	if real, err := filepath.EvalSymlinks(parent); err != nil || real != parent {
		return ""
	}
	dir, err := os.Stat(parent)
	if err != nil || !dir.IsDir() {
		return ""
	}
	file, err := os.Lstat(path)
	if err == nil {
		if !file.Mode().IsRegular() || file.Sys().(*syscall.Stat_t).Nlink != 1 {
			return ""
		}
	} else if !os.IsNotExist(err) || action != "write" {
		return ""
	}
	return operationDigest("file-v1", executor, action, fileID(dir), path)
}

func fileID(info os.FileInfo) string {
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

// The caller also checks that the display did not clip or fold its subject.
func completeSubject(s string) bool {
	return s != "" && utf8.ValidString(s) && strings.TrimSpace(s) == s &&
		!strings.HasSuffix(s, "…") && !strings.HasSuffix(s, " ...") &&
		strings.IndexFunc(s, func(r rune) bool {
			return !unicode.IsPrint(r) || r == utf8.RuneError
		}) < 0
}

func operationDigest(fields ...string) string {
	h := sha256.New()
	for _, field := range fields {
		fmt.Fprintf(h, "%d:", len(field))
		h.Write([]byte(field))
	}
	return hex.EncodeToString(h.Sum(nil))
}
