package storage

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var ErrOutsideRoot = errors.New("storage: path escapes the root")

type Disk struct {
	root string
	url  string
}

// Only the API process reads and writes the disk (it serves the files
// itself), so other local accounts get no access to uploads.
const (
	dirMode  os.FileMode = 0o750
	fileMode os.FileMode = 0o600
)

func New(root, url string) (*Disk, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absolute, dirMode); err != nil {
		return nil, err
	}
	return &Disk{root: absolute, url: strings.TrimSuffix(url, "/")}, nil
}

// resolve maps a name to its path under the root, or ErrOutsideRoot. Dotted
// and absolute names are folded inside the root ("../a" is "a"); a symbolic
// link that leads out of the root is refused.
func (d *Disk) resolve(name string) (string, error) {
	clean := filepath.Join(d.root, filepath.Clean("/"+name))
	if !strings.HasPrefix(clean, d.root+string(os.PathSeparator)) && clean != d.root {
		return "", ErrOutsideRoot
	}

	root, err := filepath.EvalSymlinks(d.root)
	if err != nil {
		return "", err
	}

	probe := clean
	for {
		real, err := filepath.EvalSymlinks(probe)
		if err == nil {
			if real != root && !strings.HasPrefix(real, root+string(os.PathSeparator)) {
				return "", ErrOutsideRoot
			}
			return clean, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}

		parent := filepath.Dir(probe)
		if parent == probe {
			return "", ErrOutsideRoot
		}
		probe = parent
	}
}

// open checks name with resolve, then opens an os.Root on the disk and
// returns the name relative to it. resolve gives the precise error; the root
// makes the file operation itself unable to leave the directory, even if a
// link is swapped in between the check and the use.
func (d *Disk) open(name string) (*os.Root, string, error) {
	path, err := d.resolve(name)
	if err != nil {
		return nil, "", err
	}
	relative, err := filepath.Rel(d.root, path)
	if err != nil {
		return nil, "", ErrOutsideRoot
	}
	root, err := os.OpenRoot(d.root)
	if err != nil {
		return nil, "", err
	}
	return root, relative, nil
}

func closeRoot(root *os.Root) { _ = root.Close() }

func (d *Disk) Put(name string, reader io.Reader) (int64, error) {
	root, relative, err := d.open(name)
	if err != nil {
		return 0, err
	}
	defer closeRoot(root)
	if err := root.MkdirAll(filepath.Dir(relative), dirMode); err != nil {
		return 0, err
	}

	file, err := root.OpenFile(relative, os.O_RDWR|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		return 0, err
	}
	written, err := io.Copy(file, reader)
	// A failed close can lose buffered bytes: it fails the write too.
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return written, err
}

func (d *Disk) PutBytes(name string, content []byte) error {
	root, relative, err := d.open(name)
	if err != nil {
		return err
	}
	defer closeRoot(root)
	if err := root.MkdirAll(filepath.Dir(relative), dirMode); err != nil {
		return err
	}
	return root.WriteFile(relative, content, fileMode)
}

func (d *Disk) Get(name string) ([]byte, error) {
	root, relative, err := d.open(name)
	if err != nil {
		return nil, err
	}
	defer closeRoot(root)
	return root.ReadFile(relative)
}

func (d *Disk) Exists(name string) bool {
	_, err := d.Size(name)
	return err == nil
}

func (d *Disk) Delete(name string) error {
	root, relative, err := d.open(name)
	if err != nil {
		return err
	}
	defer closeRoot(root)
	return root.Remove(relative)
}

func (d *Disk) Size(name string) (int64, error) {
	root, relative, err := d.open(name)
	if err != nil {
		return 0, err
	}
	defer closeRoot(root)
	info, err := root.Stat(relative)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (d *Disk) URL(name string) string {
	return d.url + "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+name)), "/")
}

func (d *Disk) Root() string { return d.root }
