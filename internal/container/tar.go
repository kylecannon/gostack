package container

import (
	"archive/tar"
	"archive/zip"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"
)

// File is a tar stream of one file at name, a path relative to the directory
// it is copied into, with mode and data.
func File(name string, mode fs.FileMode, data io.Reader, size int64) io.ReadCloser {
	return stream(func(tw *tar.Writer) error {
		err := writeParents(tw, name)
		if err != nil {
			return err
		}

		err = tw.WriteHeader(&tar.Header{
			Name: name, Mode: int64(mode.Perm()), Size: size, Typeflag: tar.TypeReg, ModTime: epoch,
		})
		if err != nil {
			return fmt.Errorf("write the header of %s: %w", name, err)
		}

		_, err = io.CopyN(tw, data, size)
		if err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}

		return nil
	})
}

// Zip is a tar stream of what the zip archive in r holds, with the mode each
// entry records made readable by every user, as the user a function runs as
// is not the one that copies its code.
func Zip(r io.ReaderAt, size int64) io.ReadCloser {
	return stream(func(tw *tar.Writer) error {
		zr, err := zip.NewReader(r, size)
		if err != nil {
			return fmt.Errorf("read the zip: %w", err)
		}

		for _, f := range zr.File {
			err = copyEntry(tw, f)
			if err != nil {
				return err
			}
		}

		return nil
	})
}

// epoch is the time every entry is written with, so the same input is the
// same stream.
var epoch = time.Unix(0, 0)

const (
	// dirMode is the mode of every directory.
	dirMode = 0o755
	// linkMode is the mode of a symlink.
	linkMode = 0o777
	// readable is the bits that make a file readable by every user.
	readable = 0o444
	// linkLimit bounds the target of a symlink.
	linkLimit = 4096
)

// copyEntry writes one zip entry to tw.
func copyEntry(tw *tar.Writer, f *zip.File) error {
	name := strings.TrimPrefix(path.Clean("/"+f.Name), "/")
	if name == "" {
		return nil
	}

	mode := f.Mode()

	switch {
	case mode.IsDir() || strings.HasSuffix(f.Name, "/"):
		err := tw.WriteHeader(&tar.Header{Name: name + "/", Mode: dirMode, Typeflag: tar.TypeDir, ModTime: epoch})
		if err != nil {
			return fmt.Errorf("write the directory %s: %w", name, err)
		}

		return nil
	case mode&fs.ModeSymlink != 0:
		target, err := readAll(f)
		if err != nil {
			return err
		}

		err = tw.WriteHeader(&tar.Header{
			Name: name, Linkname: string(target), Mode: linkMode, Typeflag: tar.TypeSymlink, ModTime: epoch,
		})
		if err != nil {
			return fmt.Errorf("write the link %s: %w", name, err)
		}

		return nil
	default:
	}

	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("open %s in the zip: %w", f.Name, err)
	}

	defer func() { _ = rc.Close() }()

	err = tw.WriteHeader(&tar.Header{
		Name: name, Mode: int64(mode.Perm() | readable), Size: int64(f.UncompressedSize64), //nolint:gosec // a zip states it
		Typeflag: tar.TypeReg, ModTime: epoch,
	})
	if err != nil {
		return fmt.Errorf("write the header of %s: %w", name, err)
	}

	_, err = io.CopyN(tw, rc, int64(f.UncompressedSize64)) //nolint:gosec // the header states the same size
	if err != nil {
		return fmt.Errorf("copy %s: %w", f.Name, err)
	}

	return nil
}

// readAll reads a small entry whole: a symlink's target.
func readAll(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("open %s in the zip: %w", f.Name, err)
	}

	defer func() { _ = rc.Close() }()

	b, err := io.ReadAll(io.LimitReader(rc, linkLimit))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", f.Name, err)
	}

	return b, nil
}

// writeParents writes a directory entry for each parent of name, outermost
// first.
func writeParents(tw *tar.Writer, name string) error {
	var parents []string
	for dir := path.Dir(name); dir != "." && dir != "/"; dir = path.Dir(dir) {
		parents = append(parents, dir)
	}

	for _, dir := range slices.Backward(parents) {
		err := tw.WriteHeader(&tar.Header{Name: dir + "/", Mode: dirMode, Typeflag: tar.TypeDir, ModTime: epoch})
		if err != nil {
			return fmt.Errorf("write the directory %s: %w", dir, err)
		}
	}

	return nil
}

// stream runs write into a tar writer on its own goroutine and returns the
// stream's read side. The goroutine ends when write returns: when the reader
// has read everything, or once it is closed, since a write to a closed pipe
// fails.
func stream(write func(*tar.Writer) error) io.ReadCloser {
	pr, pw := io.Pipe()

	go func() {
		tw := tar.NewWriter(pw)

		err := write(tw)
		if err == nil {
			err = tw.Close()
		}

		_ = pw.CloseWithError(err)
	}()

	return pr
}
