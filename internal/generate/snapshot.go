package generate

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func withinModule(rel string) bool {
	if !filepath.IsLocal(rel) {
		return false
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

func localReplacement(dir, replacement string) bool {
	if !withinModule(filepath.Clean(replacement)) {
		return false
	}
	target, err := filepath.EvalSymlinks(filepath.Join(dir, replacement))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(dir, target)
	return err == nil && withinModule(rel)
}

// maxModuleCopyBytes bounds the total logical size of regular files in one copy.
const maxModuleCopyBytes int64 = 512 << 20

var errModuleCopyLimit = errors.New("module copy exceeds 512 MiB")

func copyModule(ctx context.Context, dir, snapshot string) error {
	rel, err := filepath.Rel(dir, snapshot)
	if err != nil || filepath.IsLocal(rel) {
		return errors.New("temporary directory must be outside the source module")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	remaining := maxModuleCopyBytes
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || name == "." {
			return err
		}
		if strings.EqualFold(entry.Name(), ".git") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		dest := filepath.Join(snapshot, filepath.FromSlash(name))
		switch {
		case entry.IsDir():
			return os.Mkdir(dest, 0755)
		case entry.Type()&os.ModeSymlink != 0:
			target, err := filepath.EvalSymlinks(filepath.Join(dir, filepath.FromSlash(name)))
			if err != nil {
				return nil
			}
			rel, err := filepath.Rel(dir, target)
			if err != nil || !withinModule(rel) {
				return nil
			}
			link, err := filepath.Rel(filepath.Dir(dest), filepath.Join(snapshot, rel))
			if err != nil {
				return err
			}
			return os.Symlink(link, dest)
		case entry.Type().IsRegular():
			return copyModuleFile(ctx, root, name, dest, entry, &remaining)
		default:
			return nil
		}
	})
	if err != nil {
		return err
	}
	return ctx.Err()
}

func copyModuleFile(ctx context.Context, root *os.Root, name, dest string, entry fs.DirEntry, remaining *int64) error {
	info, err := entry.Info()
	if err != nil {
		return err
	}
	if info.Size() > *remaining {
		return errModuleCopyLimit
	}
	src, err := root.Open(name)
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm()|0600)
	if err != nil {
		return err
	}
	reader := moduleCopyReader{ctx, src}
	n, err := io.Copy(out, io.LimitReader(reader, *remaining))
	*remaining -= n
	if err == nil && *remaining == 0 {
		// Check for growth after Info without writing past the limit.
		var extra [1]byte
		if n, readErr := reader.Read(extra[:]); n > 0 {
			err = errModuleCopyLimit
		} else if !errors.Is(readErr, io.EOF) {
			err = readErr
		}
	}
	return errors.Join(err, out.Close())
}

type moduleCopyReader struct {
	ctx context.Context
	src io.Reader
}

func (r moduleCopyReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(buf)
}
