// SPDX-License-Identifier: AGPL-3.0-or-later

package artifact

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Unpack materializes the tar.gz in r under dst and returns the manifest of
// what it wrote, with Hash set to the SHA-256 of the stream it consumed (so the
// caller can compare it against the hash it expected without a second pass).
// dst is created if missing.
//
// Every rejection here is a rejection of the *whole archive*, not a skipped
// entry. A tar that tries to escape its destination is not a tar with one bad
// file in it — it is an attack, and honouring the other 99 entries would leave
// the caller with a half-written tree it believes is complete. The rules:
//
//   - no absolute paths and no ".." components, after cleaning;
//   - symlinks are allowed only when the link target resolves back inside dst.
//     Path-only checks are not enough: "link -> /etc" is a relative-looking name
//     with an absolute target, and a later entry writing through it lands
//     outside dst;
//   - hard links are rejected outright — their target is an inode, so a hard
//     link to a file outside dst hands over write access to it;
//   - devices, FIFOs and sockets are rejected: an artifact is content;
//   - the decompressed total is bounded: by the configured limit when one is
//     set, else by the destination filesystem's free space (a gzip bomb is a
//     few KiB that expands to terabytes, and "unlimited" must still stop
//     before the disk does).
func Unpack(r io.Reader, dst string) (Manifest, error) {
	return unpack(r, dst, 0, 0, nil)
}

// UnpackLimited is Unpack with the receiver-side bounds a wire-supplied pack
// must have: an actor that sends the bytes can always lie about their size,
// and a compression bomb expands inside this process's disk budget. limit
// bounds decompressed output, minFree keeps that many bytes free.
func UnpackLimited(r io.Reader, dst string, limit, minFree int64) (Manifest, error) {
	return unpack(r, dst, limit, minFree, nil)
}

// unpack is Unpack with an explicit byte limit, a free-space watermark, and
// an optional skip set: a positive limit rejects archives whose
// compressed or decompressed size exceeds it; 0 instead refuses entries that
// would push the destination's free space below minFree — the honest bound
// when no fixed cap is configured. Entries at or below a key in skip — keys
// match a leading path prefix, so ".git" covers the dir and
// ".github/workflows" the subtree — are not written and not listed in
// Entries (counted in Manifest.Skipped, named in Manifest.SkippedPaths);
// paths under non-matching leading elements are inert content, not the
// checkout's own plumbing, and unpack normally.
func unpack(r io.Reader, dst string, limit, minFree int64, skip map[string]bool) (Manifest, error) {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return Manifest{}, fmt.Errorf("artifact: create dst: %w", err)
	}
	root, err := filepath.Abs(dst)
	if err != nil {
		return Manifest{}, fmt.Errorf("artifact: resolve dst: %w", err)
	}
	// EvalSymlinks so the containment check compares real paths: if dst itself
	// is reached through a symlink, an entry inside it is not an escape.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	h := sha256.New()
	counter := &countingWriter{w: io.Discard}
	// Cap the compressed side when a limit is configured, so a stream that
	// never ends cannot be read forever; the decompressed bound below is the
	// one a bomb hits first either way.
	var clipped io.Reader = r
	if limit > 0 {
		clipped = io.LimitReader(r, limit+1)
	}
	src := io.TeeReader(clipped, io.MultiWriter(h, counter))

	gz, err := gzip.NewReader(src)
	if err != nil {
		return Manifest{}, fmt.Errorf("artifact: gzip reader: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var meta []EntryMeta
	var written int64
	var skipped int
	var skippedPaths []string
	var entries int
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Manifest{}, fmt.Errorf("artifact: read tar: %w", err)
		}
		// The cap is on every entry, not just the regular files meta
		// records: an archive of empty directories compresses to almost
		// nothing and would otherwise run an unbounded MkdirAll/Symlink
		// sweep — an inode flood that no byte limit ever sees.
		entries++
		if entries > maxEntries {
			return Manifest{}, fmt.Errorf("%w: more than %d entries", ErrTooLarge, maxEntries)
		}
		rel, err := safeRel(hdr.Name)
		if err != nil {
			return Manifest{}, err
		}
		if skippedEntry(rel, skip) {
			skipped++
			if len(skippedPaths) < maxSkippedPaths {
				skippedPaths = append(skippedPaths, filepath.ToSlash(rel))
			}
			continue
		}
		target := filepath.Join(root, rel)
		realTarget, err := ancestorsInside(root, target)
		if err != nil {
			return Manifest{}, err
		}
		if realRel, rerr := filepath.Rel(root, realTarget); rerr == nil && skippedEntry(realRel, skip) {
			skipped++
			if len(skippedPaths) < maxSkippedPaths {
				skippedPaths = append(skippedPaths, filepath.ToSlash(realRel))
			}
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, lerr := os.Lstat(realTarget); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
				if ln, rerr := os.Readlink(realTarget); rerr == nil {
					linkDst, cerr := checkLinkTarget(root, filepath.Dir(realTarget), rel, ln)
					if cerr != nil {
						return Manifest{}, cerr
					}
					if linkRel, rerr2 := filepath.Rel(root, linkDst); rerr2 == nil && skippedEntry(linkRel, skip) {
						skipped++
						if len(skippedPaths) < maxSkippedPaths {
							skippedPaths = append(skippedPaths, filepath.ToSlash(rel))
						}
						continue
					}
				}
			}
			if err := os.MkdirAll(realTarget, dirMode(hdr)); err != nil {
				return Manifest{}, fmt.Errorf("artifact: mkdir %s: %w", rel, err)
			}
		case tar.TypeReg:
			written += hdr.Size
			if limit > 0 && written > limit {
				return Manifest{}, fmt.Errorf("%w: decompressed content exceeds %d bytes", ErrTooLarge, limit)
			}
			if limit <= 0 {
				// Unbounded mode's bound is the volume itself: refuse the
				// entry that cannot fit inside the watermark rather than
				// writing until ENOSPC — a filesystem driven to zero takes
				// SQLite's WAL down with it, which is a much worse failure
				// than a rejected artifact.
				if avail, ok := FreeBytes(root); ok && hdr.Size > avail-minFree {
					return Manifest{}, fmt.Errorf("%w: entry %s declares %d bytes with %d free (min %d)", ErrNoSpace, rel, hdr.Size, avail, minFree)
				}
			}
			if err := os.MkdirAll(filepath.Dir(realTarget), 0o755); err != nil {
				return Manifest{}, fmt.Errorf("artifact: mkdir %s: %w", filepath.Dir(rel), err)
			}
			landed, err := writeRegular(tr, realTarget, fileMode(hdr), hdr.Size)
			if err != nil {
				return Manifest{}, fmt.Errorf("artifact: write %s: %w", rel, err)
			}
			meta = append(meta, EntryMeta{Path: filepath.ToSlash(rel), Mode: landed, ArchiveMode: fileMode(hdr), Size: hdr.Size})
		case tar.TypeSymlink:
			linkDst, err := checkLinkTarget(root, filepath.Dir(realTarget), rel, hdr.Linkname)
			if err != nil {
				return Manifest{}, err
			}
			if len(skip) > 0 {
				if linkRel, rerr := filepath.Rel(root, linkDst); rerr == nil && skippedEntry(linkRel, skip) {
					skipped++
					if len(skippedPaths) < maxSkippedPaths {
						skippedPaths = append(skippedPaths, filepath.ToSlash(rel))
					}
					continue
				}
			}
			if err := os.MkdirAll(filepath.Dir(realTarget), 0o755); err != nil {
				return Manifest{}, fmt.Errorf("artifact: mkdir %s: %w", filepath.Dir(rel), err)
			}
			// Same read-only trap as writeRegular: Windows refuses to remove
			// a read-only file (the error is deliberately ignored here), and
			// the following Symlink then dies "file exists" on exactly the
			// re-extracted git trees this path serves. Clear the attribute
			// first so the replace can land on every platform. The guard is
			// "not a symlink": os.Chmod follows links, so chmodding a link
			// that happens to sit at target would retag whatever it points
			// at — the link itself needs no permission to be removed.
			if fi, lerr := os.Lstat(realTarget); lerr == nil && fi.Mode()&os.ModeSymlink == 0 {
				_ = os.Chmod(realTarget, 0o666)
			}
			_ = os.Remove(realTarget)
			if err := os.Symlink(hdr.Linkname, realTarget); err != nil {
				return Manifest{}, fmt.Errorf("artifact: symlink %s: %w", rel, err)
			}
		case tar.TypeLink:
			return Manifest{}, fmt.Errorf("artifact: refusing hard link %q -> %q: its target is an inode, which can lie outside the destination", rel, hdr.Linkname)
		default:
			return Manifest{}, fmt.Errorf("artifact: refusing entry %q of tar type %d: an artifact holds files and directories only", rel, hdr.Typeflag)
		}
	}

	// Drain whatever follows the gzip member so the hash covers the full stream
	// the sender sent, matching what Pack hashed.
	if _, err := io.Copy(io.Discard, src); err != nil {
		return Manifest{}, fmt.Errorf("artifact: drain stream: %w", err)
	}
	if limit > 0 && counter.n > limit {
		return Manifest{}, fmt.Errorf("%w: archive is larger than %d bytes", ErrTooLarge, limit)
	}
	return Manifest{Hash: hex.EncodeToString(h.Sum(nil)), Size: counter.n,
		Entries: meta, Skipped: skipped, SkippedPaths: skippedPaths}, nil
}

// maxSkippedPaths bounds how many declined paths a manifest carries: enough to
// show the operator exactly which protected entries were withheld, without
// letting a padded archive grow the manifest unboundedly.
const maxSkippedPaths = 64

// skippedEntry reports whether rel lands inside a protected path. A key
// matches the entry itself or any descent below it, so whole directories
// (".vscode", ".git") and single files ("Jenkinsfile", or a subtree like
// ".github/workflows") all work as keys — and a key only ever matches at the
// head of the path: a vendored checkout's nested "vendor/x/.git" remains
// inert content, not the destination's own plumbing.
func skippedEntry(rel string, skip map[string]bool) bool {
	if len(skip) == 0 {
		return false
	}
	normRel := strings.ToLower(filepath.ToSlash(rel))
	for k := range skip {
		normK := strings.ToLower(strings.TrimSuffix(filepath.ToSlash(k), "/"))
		if normRel == normK || strings.HasPrefix(normRel, normK+"/") {
			return true
		}
	}
	return false
}

// safeRel validates a tar entry name and returns the relative path to write.
// It rejects rather than sanitizes: an entry named "../../etc/passwd" has no
// safe interpretation, and quietly rewriting it to "etc/passwd" would write a
// file the archive never described.
func safeRel(name string) (string, error) {
	slash := filepath.ToSlash(name)
	if slash == "" {
		return "", fmt.Errorf("artifact: refusing entry with empty name")
	}
	if strings.HasPrefix(slash, "/") || filepath.IsAbs(name) {
		return "", fmt.Errorf("artifact: refusing absolute path %q", name)
	}
	// Reject the drive-letter and UNC forms too: on a non-Windows host
	// filepath.IsAbs says no, but the archive may be unpacked on Windows later.
	if len(slash) >= 2 && slash[1] == ':' {
		return "", fmt.Errorf("artifact: refusing absolute path %q", name)
	}
	clean := filepath.Clean(filepath.FromSlash(strings.TrimSuffix(slash, "/")))
	if clean == "." || clean == string(filepath.Separator) {
		return "", fmt.Errorf("artifact: refusing entry %q", name)
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("artifact: refusing path traversal %q", name)
	}
	return clean, nil
}

const maxSymlinkHops = 40

func isAbsoluteOrDriveTarget(p string) bool {
	slash := filepath.ToSlash(p)
	if filepath.IsAbs(p) || strings.HasPrefix(slash, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	return len(slash) >= 2 && slash[1] == ':'
}

// resolveUnderRoot walks relPath segment-by-segment starting from startDir
// (which must already lie within root) without pre-running filepath.Clean, so
// symlink-plus-".." sequences such as "l1/.." resolve l1 before stepping up.
// Every intermediate hop and parent step must stay inside root.
func resolveUnderRoot(root, startDir, relPath string, hops *int) (string, error) {
	if !contains(root, startDir) {
		return "", fmt.Errorf("artifact: refusing %q: target resolves outside the destination", relPath)
	}
	cur := startDir
	for _, seg := range strings.Split(filepath.ToSlash(relPath), "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			if !contains(root, cur) {
				return "", fmt.Errorf("artifact: refusing %q: target resolves outside the destination", relPath)
			}
			continue
		}
		next := filepath.Join(cur, seg)
		fi, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				cur = next
				continue
			}
			return "", fmt.Errorf("artifact: stat %s: %w", next, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			*hops++
			if *hops > maxSymlinkHops {
				return "", fmt.Errorf("artifact: refusing %q: too many symlink hops", relPath)
			}
			target, rerr := os.Readlink(next)
			if rerr != nil {
				return "", fmt.Errorf("artifact: readlink %s: %w", next, rerr)
			}
			if isAbsoluteOrDriveTarget(target) {
				return "", fmt.Errorf("artifact: refusing symlink %q -> %q: absolute target escapes the destination", relPath, target)
			}
			resolved, rerr := resolveUnderRoot(root, cur, target, hops)
			if rerr != nil {
				return "", rerr
			}
			cur = resolved
			continue
		}
		cur = next
	}
	if !contains(root, cur) {
		return "", fmt.Errorf("artifact: refusing %q: target resolves outside the destination", relPath)
	}
	return cur, nil
}

// checkLinkTarget is the check the audit flagged as missing in updater's
// untargz (P3-12): a symlink's *name* being safe says nothing about where it
// points. The target is resolved component-by-component relative to the
// resolved parent directory holding the link and must stay inside root.
func checkLinkTarget(root, realParent, rel, linkname string) (string, error) {
	if linkname == "" {
		return "", fmt.Errorf("artifact: refusing symlink %q with empty target", rel)
	}
	if isAbsoluteOrDriveTarget(linkname) {
		return "", fmt.Errorf("artifact: refusing symlink %q -> %q: absolute target escapes the destination", rel, linkname)
	}
	hops := 0
	resolved, err := resolveUnderRoot(root, realParent, linkname, &hops)
	if err != nil {
		return "", fmt.Errorf("artifact: refusing symlink %q -> %q: %w", rel, linkname, err)
	}
	if !contains(root, resolved) {
		return "", fmt.Errorf("artifact: refusing symlink %q -> %q: target resolves outside the destination", rel, linkname)
	}
	return resolved, nil
}

// contains reports whether path is root itself or lies beneath it. The
// separator suffix stops "/tmp/a" from being read as inside "/tmp/ab".
func contains(root, path string) bool {
	if path == root {
		return true
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

// ancestorsInside verifies that path's parent chain stays under root in the
// filesystem, not just textually, and returns the resolved destination path
// with the leaf base name attached.
func ancestorsInside(root, path string) (string, error) {
	rel, err := filepath.Rel(root, filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("artifact: refusing %q: outside the destination", path)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("artifact: refusing %q: outside the destination", path)
	}
	hops := 0
	resolvedParent, err := resolveUnderRoot(root, root, rel, &hops)
	if err != nil {
		return "", fmt.Errorf("artifact: refusing %q: lands outside the destination through a pre-existing link: %w", path, err)
	}
	return filepath.Join(resolvedParent, filepath.Base(path)), nil
}

// createTempBeside creates the empty staging file writeRegular renames onto
// path, returning its name and an open handle.
//
// The name is random rather than path+".partial" because a fixed staging name
// is a pre-planted link away from an arbitrary write: an archive shipping an
// entry "x" would have the extraction open "x.partial", and if that name
// already existed as a symlink to /etc/passwd the entry's bytes would stream
// through it. O_EXCL turns the name into a claim rather than a lookup — an
// existing anything at that name fails the create instead of being followed —
// and the random suffix makes the claim unguessable, so the archive cannot
// pre-place it either. O_CREATE with the archive's mode (not os.CreateTemp's
// 0600) keeps the umask semantics the caller's manifest depends on.
func createTempBeside(path string, mode os.FileMode) (string, *os.File, error) {
	dir, base := filepath.Split(path)
	for attempt := 0; attempt < 32; attempt++ {
		var salt [8]byte
		if _, err := rand.Read(salt[:]); err != nil {
			return "", nil, err
		}
		name := filepath.Join(dir, base+".panda-"+hex.EncodeToString(salt[:])+".partial")
		f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_EXCL, mode)
		if err == nil {
			return name, f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", nil, err
		}
	}
	return "", nil, fmt.Errorf("artifact: no unused staging name beside %q", path)
}

// writeRegular streams exactly size bytes into path through a temp file and an
// atomic rename, so a partially written file never appears at the final name —
// and never at a name a concurrent reader might pick up as complete. It
// returns the mode the file landed with — the archive's mode merged with the
// exec-bit rule below and masked by the process umask — so a manifest entry
// describes the file a verifier will stat, not the request that produced it.
func writeRegular(r io.Reader, path string, mode os.FileMode, size int64) (os.FileMode, error) {
	// A packer that cannot express POSIX exec bits reports every file without
	// them (Windows fi.Mode().Perm() is 0666 on a regular file), so an archive
	// mode carrying no exec bits is "unknown", not "strip them": an existing
	// executable keeps its bits or every project-tree adoption from such a
	// peer silently de-executabilizes the checkout's scripts. The trade-off —
	// a POSIX packer's deliberate chmod -x then fails to propagate — is the
	// better error: a stale exec bit is harmless next to scripts that stop
	// running. New files get the archive mode verbatim. The probe is Lstat:
	// only a regular file at the very path carries its own bits over, not
	// whatever a symlink there happens to point at.
	if mode&0o111 == 0 {
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
			mode |= fi.Mode().Perm() & 0o111
		}
	}
	tmp, f, err := createTempBeside(path, mode)
	if err != nil {
		return mode, err
	}
	// What actually landed can differ from the request: the umask filters the
	// mode at create time, and the manifest must describe the file a verifier
	// will stat rather than the mode the archive asked for.
	landed := mode
	if fi, err := f.Stat(); err == nil {
		landed = fi.Mode().Perm()
	}
	n, err := io.Copy(f, io.LimitReader(r, size))
	if err != nil {
		f.Close()
		os.Remove(tmp)
		return landed, err
	}
	if n != size {
		f.Close()
		os.Remove(tmp)
		return landed, fmt.Errorf("truncated entry: %d of %d bytes", n, size)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return landed, err
	}
	// A destination that already exists may be read-only — git marks every
	// object file read-only, and a re-extraction of the same tree lands
	// exactly on those — and Windows refuses the overwrite rename with
	// ACCESS_DENIED in that case. Clearing the attribute first keeps the
	// atomic-rename contract on every platform: the chmod touches only the
	// doomed old inode, the rename still installs tmp's mode and contents.
	// Lstat, and links are skipped: os.Chmod follows a symlink to its target,
	// so a pre-existing link at path would retag an unrelated file while the
	// rename that replaces the link needs no permission from it.
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink == 0 {
		_ = os.Chmod(path, landed|0o200)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return landed, err
	}
	return landed, nil
}

// fileMode returns a sane permission set for a file entry: an archive may
// carry mode 0, and a 0-perm file is unreadable even by its owner.
func fileMode(hdr *tar.Header) os.FileMode {
	mode := os.FileMode(hdr.Mode).Perm()
	if mode == 0 {
		mode = 0o644
	}
	return mode
}

// dirMode is fileMode for directories, which additionally need the execute bit
// to be traversable at all.
func dirMode(hdr *tar.Header) os.FileMode {
	mode := os.FileMode(hdr.Mode).Perm()
	if mode&0o100 == 0 {
		mode = 0o755
	}
	return mode
}

// Hash returns the hex SHA-256 of the file at path — the artifact's name in
// storage, and the value a receiver compares against after a chunked transfer.
func Hash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
