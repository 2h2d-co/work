package work

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func atomicWritePrivateFile(targetPath string, data []byte) error {
	clean := filepath.Clean(targetPath)
	dir := filepath.Dir(clean)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	root, err := openRealDirRoot(dir, "target directory")
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return atomicWritePrivateFileInRoot(root, filepath.Base(clean), data)
}

func fileExists(p string) (bool, error) {
	_, err := os.Stat(p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func ensurePrivateDir(p string, label string) error {
	info, err := os.Lstat(filepath.Clean(p))
	if err != nil {
		return fmt.Errorf("stat %s %s: %w", label, p, err)
	}
	return ensurePrivateInfo(p, label, info, true, 0o700)
}

func ensurePrivateDirIfExists(p string, label string) error {
	info, err := os.Lstat(filepath.Clean(p))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s %s: %w", label, p, err)
	}
	return ensurePrivateInfo(p, label, info, true, 0o700)
}

func ensurePrivateInfo(p string, label string, info os.FileInfo, wantDir bool, privateMode os.FileMode) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s %s must not be a symlink", label, p)
	}
	if wantDir {
		if !info.IsDir() {
			return fmt.Errorf("%s %s is not a directory", label, p)
		}
	} else {
		if info.IsDir() {
			return fmt.Errorf("%s %s is a directory", label, p)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s %s is not a regular file", label, p)
		}
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return fmt.Errorf("%s %s is accessible by group or others; set mode %04o", label, p, privateMode)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s %s owner could not be determined", label, p)
	}
	if ownerUID, currentUID := int(stat.Uid), os.Getuid(); ownerUID != currentUID {
		return fmt.Errorf("%s %s is owned by uid %d, want uid %d", label, p, ownerUID, currentUID)
	}
	return nil
}

func makeDirsWritable(p string) {
	info, err := os.Lstat(p)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if info.Mode().Perm()&0o700 != 0o700 {
		_ = os.Chmod(p, info.Mode().Perm()|0o700)
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return
	}
	for _, entry := range entries {
		makeDirsWritable(filepath.Join(p, entry.Name()))
	}
}

func makeDirsWritableInRoot(rootFS *os.Root, relPath string) {
	info, err := rootFS.Lstat(relPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if info.Mode().Perm()&0o700 != 0o700 {
		_ = rootFS.Chmod(relPath, info.Mode().Perm()|0o700)
	}
	subRoot, err := rootFS.OpenRoot(relPath)
	if err != nil {
		return
	}
	defer func() { _ = subRoot.Close() }()
	entries, err := readDirInRoot(subRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		makeDirsWritableInRoot(subRoot, entry.Name())
	}
}

func retryRemove(removeFn func() error, chmodFn func()) error {
	backoffs := []time.Duration{
		50 * time.Millisecond,
		100 * time.Millisecond,
		200 * time.Millisecond,
		400 * time.Millisecond,
		600 * time.Millisecond,
	}
	err := removeFn()
	if err != nil && (errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES)) {
		chmodFn()
		err = removeFn()
	}
	for _, wait := range backoffs {
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrPermission) &&
			!errors.Is(err, syscall.EACCES) &&
			!errors.Is(err, syscall.EBUSY) &&
			!errors.Is(err, syscall.ENOTEMPTY) {
			return err
		}
		time.Sleep(wait)
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) {
			chmodFn()
		}
		err = removeFn()
	}
	return err
}

func removeAllWithRetry(p string) error {
	return retryRemove(
		func() error { return os.RemoveAll(p) },
		func() { makeDirsWritable(p) },
	)
}

func removeAllInRootWithRetry(rootDir string, relPath string) error {
	cleanedRel := filepath.Clean(filepath.FromSlash(strings.TrimSpace(relPath)))
	if cleanedRel == "" || cleanedRel == "." || filepath.IsAbs(cleanedRel) || cleanedRel == ".." || strings.HasPrefix(cleanedRel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("invalid relative path %q for root removal", relPath)
	}
	canonicalRoot, err := validateRealDirRoot(rootDir)
	if err != nil {
		return err
	}
	rootFS, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return fmt.Errorf("open root %s: %w", canonicalRoot, err)
	}
	defer func() { _ = rootFS.Close() }()

	if parentRel := filepath.Dir(cleanedRel); parentRel != "." {
		sub, subErr := openRealSubpathRoot(rootFS, filepath.ToSlash(parentRel), "removal parent")
		if subErr != nil {
			if errors.Is(subErr, os.ErrNotExist) {
				return nil
			}
			return subErr
		}
		_ = sub.Close()
	}
	return retryRemove(
		func() error { return rootFS.RemoveAll(cleanedRel) },
		func() { makeDirsWritableInRoot(rootFS, cleanedRel) },
	)
}

func validateRealDirRoot(root string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(root))
	if cleaned == "" {
		return "", errors.New("root directory path must not be empty")
	}
	info, err := os.Lstat(cleaned)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("root directory %s must not be a symlink", root)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("root path %s is not a directory", root)
	}
	return filepath.EvalSymlinks(cleaned)
}

func randomTempSuffix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate temp suffix: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func validateRootEntryName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`+"\x00") {
		return fmt.Errorf("invalid root entry name %q", name)
	}
	return nil
}

func openRealDirRoot(dir string, label string) (*os.Root, error) {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." {
		return nil, fmt.Errorf("%s path is required", label)
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return nil, fmt.Errorf("stat %s %s: %w", label, clean, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("%s %s must be a real directory", label, clean)
	}
	root, err := os.OpenRoot(clean)
	if err != nil {
		return nil, fmt.Errorf("open %s root %s: %w", label, clean, err)
	}
	return root, nil
}

func openRealSubdirRoot(parent *os.Root, name string, label string) (*os.Root, error) {
	if err := validateRootEntryName(name); err != nil {
		return nil, err
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("stat %s %q: %w", label, name, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("%s %q must be a real directory", label, name)
	}
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, fmt.Errorf("open %s %q: %w", label, name, err)
	}
	return sub, nil
}

func ensureDirInRoot(root *os.Root, relDir string) (*os.Root, error) {
	return walkSubpathInRoot(root, relDir, "directory", true)
}

func openRealSubpathRoot(root *os.Root, relDir string, label string) (*os.Root, error) {
	return walkSubpathInRoot(root, relDir, label, false)
}

func walkSubpathInRoot(root *os.Root, relDir string, label string, create bool) (*os.Root, error) {
	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(relDir)))
	if cleaned == "" || cleaned == "." {
		return root.OpenRoot(".")
	}
	if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("invalid %s relative path %q", label, relDir)
	}
	cur := root
	ownsCur := false
	closeCur := func() {
		if ownsCur && cur != nil {
			_ = cur.Close()
		}
	}
	for _, comp := range strings.Split(cleaned, "/") {
		if err := validateRootEntryName(comp); err != nil {
			closeCur()
			return nil, err
		}
		if create {
			info, err := cur.Lstat(comp)
			switch {
			case errors.Is(err, os.ErrNotExist):
				if mkErr := cur.Mkdir(comp, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
					closeCur()
					return nil, fmt.Errorf("create %s %q: %w", label, comp, mkErr)
				}
			case err != nil:
				closeCur()
				return nil, fmt.Errorf("stat %s %q: %w", label, comp, err)
			case info.Mode()&os.ModeSymlink != 0 || !info.IsDir():
				closeCur()
				return nil, fmt.Errorf("%s component %q must be a real directory, not a symlink", label, comp)
			}
			next, err := cur.OpenRoot(comp)
			closeCur()
			if err != nil {
				return nil, fmt.Errorf("open %s %q: %w", label, comp, err)
			}
			cur = next
		} else {
			next, err := openRealSubdirRoot(cur, comp, label)
			closeCur()
			if err != nil {
				return nil, err
			}
			cur = next
		}
		ownsCur = true
	}
	return cur, nil
}

func readDirInRoot(root *os.Root) ([]os.DirEntry, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return dir.ReadDir(-1)
}

func checkDestReplaceableInRoot(root *os.Root, name string) error {
	if err := validateRootEntryName(name); err != nil {
		return err
	}
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// A leaf symlink is safe to replace atomically via temp-file + root.Rename,
	// because renameat unlinks the symlink entry without ever following its target.
	// Intermediate directory symlinks are rejected earlier by ensureDirInRoot.
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if info.IsDir() {
		return fmt.Errorf("destination %q is a directory", name)
	}
	return nil
}

func atomicWritePrivateFileInRoot(root *os.Root, name string, data []byte) (err error) {
	if err := checkDestReplaceableInRoot(root, name); err != nil {
		return err
	}
	suffix, err := randomTempSuffix()
	if err != nil {
		return err
	}
	tmpName := ".work-tmp-" + suffix
	tmp, err := root.OpenFile(tmpName, os.O_CREATE|os.O_WRONLY|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create temp file %q: %w", tmpName, err)
	}
	defer func() {
		if removeErr := root.Remove(tmpName); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if _, err := tmp.Write(data); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Sync(); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmpName, name); err != nil {
		return fmt.Errorf("replace %q: %w", name, err)
	}
	return nil
}

func copyFileToRoot(srcPath string, dstRoot *os.Root, dstName string, perm os.FileMode) (err error) {
	if err := checkDestReplaceableInRoot(dstRoot, dstName); err != nil {
		return err
	}
	in, err := os.Open(filepath.Clean(srcPath))
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := in.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	inInfo, err := in.Stat()
	if err != nil {
		return err
	}
	if !inInfo.Mode().IsRegular() {
		return fmt.Errorf("source %s is not a regular file", srcPath)
	}
	if perm == 0 {
		perm = 0o600
	}
	return writeReaderAtomicallyToRoot(in, dstRoot, dstName, perm)
}

func copyFileBetweenRoots(srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string, perm os.FileMode) (err error) {
	if err := validateRootEntryName(srcName); err != nil {
		return err
	}
	if err := checkDestReplaceableInRoot(dstRoot, dstName); err != nil {
		return err
	}
	in, err := srcRoot.OpenFile(srcName, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := in.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	inInfo, err := in.Stat()
	if err != nil {
		return err
	}
	if !inInfo.Mode().IsRegular() {
		return fmt.Errorf("source %q is not a regular file", srcName)
	}
	if perm == 0 {
		perm = inInfo.Mode().Perm()
	}
	if perm == 0 {
		perm = 0o600
	}
	return writeReaderAtomicallyToRoot(in, dstRoot, dstName, perm)
}

func writeReaderAtomicallyToRoot(in io.Reader, dstRoot *os.Root, dstName string, perm os.FileMode) (err error) {
	suffix, err := randomTempSuffix()
	if err != nil {
		return err
	}
	tmpName := ".work-tmp-" + suffix
	out, err := dstRoot.OpenFile(tmpName, os.O_CREATE|os.O_WRONLY|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	defer func() {
		if removeErr := dstRoot.Remove(tmpName); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()
	if err := out.Chmod(perm); err != nil {
		return errors.Join(err, out.Close())
	}
	if _, copyErr := io.Copy(out, in); copyErr != nil {
		return errors.Join(copyErr, out.Close())
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := dstRoot.Rename(tmpName, dstName); err != nil {
		return fmt.Errorf("replace %q: %w", dstName, err)
	}
	return nil
}

func copyFile(srcPath string, dstPath string, perm os.FileMode) error {
	cleanDst := filepath.Clean(dstPath)
	parentRoot, err := openRealDirRoot(filepath.Dir(cleanDst), "destination directory")
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	return copyFileToRoot(srcPath, parentRoot, filepath.Base(cleanDst), perm)
}

func copyDirNoSymlinks(srcDir string, dstDir string) error {
	cleanDst := filepath.Clean(dstDir)
	if _, err := os.Lstat(cleanDst); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(cleanDst, 0o700); mkErr != nil {
			return mkErr
		}
	}
	dstRoot, err := openRealDirRoot(cleanDst, "destination directory")
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()
	return copyDirNoSymlinksInRoot(srcDir, dstRoot)
}

func copyDirNoSymlinksInRoot(srcDir string, dstRoot *os.Root) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		srcPath := filepath.Join(srcDir, name)
		info, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			childRoot, mkErr := ensureDirInRoot(dstRoot, name)
			if mkErr != nil {
				return mkErr
			}
			copyErr := copyDirNoSymlinksInRoot(srcPath, childRoot)
			_ = childRoot.Close()
			if copyErr != nil {
				return copyErr
			}
			continue
		}
		if info.Mode().IsRegular() {
			if err := copyFileToRoot(srcPath, dstRoot, name, info.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveCanonicalPathWithAncestor(p string) (string, error) {
	absPath, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil {
		return resolved, nil
	}
	cur := absPath
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return absPath, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, evalErr := filepath.EvalSymlinks(cur); evalErr == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
	}
}

func hostPathsOverlap(a string, b string) (bool, error) {
	cleanA, cleanB := strings.TrimSpace(a), strings.TrimSpace(b)
	if cleanA == "" || cleanB == "" {
		return false, nil
	}
	canonA, err := resolveCanonicalPathWithAncestor(cleanA)
	if err != nil {
		return false, err
	}
	canonB, err := resolveCanonicalPathWithAncestor(cleanB)
	if err != nil {
		return false, err
	}
	if canonA == canonB {
		return true, nil
	}
	if rel, relErr := filepath.Rel(canonA, canonB); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return true, nil
	}
	if rel, relErr := filepath.Rel(canonB, canonA); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return true, nil
	}
	return false, nil
}

func isPathWithin(child string, root string) bool {
	canonChild, err := resolveCanonicalPathWithAncestor(child)
	if err != nil {
		return false
	}
	canonRoot, err := resolveCanonicalPathWithAncestor(root)
	if err != nil {
		return false
	}
	if canonChild == canonRoot {
		return true
	}
	rel, err := filepath.Rel(canonRoot, canonChild)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// removePathInRootNoFollow removes relPath (slash-separated) beneath root
// without traversing symlinks in parent directories. Missing entries are a no-op.
func removePathInRootNoFollow(root *os.Root, relPath string) error {
	cleaned := path.Clean(strings.TrimSpace(relPath))
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("invalid relative removal path %q", relPath)
	}
	parent := path.Dir(cleaned)
	leaf := path.Base(cleaned)
	if err := validateRootEntryName(leaf); err != nil {
		return err
	}
	parentRoot := root
	if parent != "." {
		sub, err := openRealSubpathRoot(root, parent, "session home parent")
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		defer func() { _ = sub.Close() }()
		parentRoot = sub
	}
	if _, err := parentRoot.Lstat(leaf); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return parentRoot.RemoveAll(leaf)
}
