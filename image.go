package main

// Step 8: images made of layers.
//
// A layer is a folder of files. An image is an ordered list of layers, bottom
// first. To run an image, the child mounts them with overlayfs: every layer
// read-only underneath, one fresh empty folder on top that takes all the
// writes. Reading a file looks through the stack from the top down; writing
// to a file that only exists lower down first copies it up into the top
// folder; deleting one leaves a "whiteout" marker in the top folder that
// hides the lower copy. The lower layers are never touched, so any number of
// containers can share them.
//
// `build` is the same trick used to make a layer: run a command on an image,
// keep what the top folder collected, and that folder is the new layer.
//
// On disk (under the store, ./store by default):
//
//	layers/<id>/        one layer, an ordinary folder tree
//	images/<name>.json  {"Layers": ["<id>", ...]} bottom first
//	containers/<pid>-<random>/   a running container's top folder, scratch and mount point

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

type image struct {
	Layers []string // layer ids, bottom first
}

var imageName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func checkImageName(name string) error {
	if !imageName.MatchString(name) {
		return fmt.Errorf("bad image name %q (use lowercase letters, digits, . _ -)", name)
	}
	return nil
}

// storeDir is where layers and images live. LIMPET_STORE overrides the
// default ./store. It has to be on a filesystem overlayfs can use as its top
// folder (ext4 and xfs are fine) and its path can't contain "," or ":",
// which overlayfs uses as separators in its mount options.
func storeDir() (string, error) {
	dir := os.Getenv("LIMPET_STORE")
	if dir == "" {
		dir = "store"
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(abs, ",:") {
		return "", fmt.Errorf("store path %q can't contain ',' or ':'", abs)
	}
	for _, sub := range []string{"layers", "images", "containers"} {
		if err := os.MkdirAll(filepath.Join(abs, sub), 0o755); err != nil {
			return "", err
		}
	}
	return abs, nil
}

func layerDir(store, id string) string { return filepath.Join(store, "layers", id) }

func loadImage(store, name string) (image, error) {
	var img image
	if err := checkImageName(name); err != nil {
		return img, err
	}
	b, err := os.ReadFile(filepath.Join(store, "images", name+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return img, fmt.Errorf("no image named %q (see: limpet images)", name)
	}
	if err != nil {
		return img, err
	}
	if err := json.Unmarshal(b, &img); err != nil || len(img.Layers) == 0 {
		return img, fmt.Errorf("image %q is damaged", name)
	}
	for _, id := range img.Layers {
		if _, err := os.Stat(layerDir(store, id)); err != nil {
			return img, fmt.Errorf("image %q is missing layer %s", name, id)
		}
	}
	return img, nil
}

// saveImage writes the file under a temporary name and renames it, so a
// crash can't leave a half-written image under the real name.
func saveImage(store, name string, img image) error {
	b, err := json.Marshal(img)
	if err != nil {
		return err
	}
	final := filepath.Join(store, "images", name+".json")
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

func newLayerID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// importImage turns an ordinary folder (such as ./rootfs) into a one-layer
// image. This is the base everything else is built on.
func importImage(name, src string) error {
	if err := checkImageName(name); err != nil {
		return err
	}
	if st, err := os.Stat(src); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a folder", src)
	}
	store, err := storeDir()
	if err != nil {
		return err
	}
	id := newLayerID()
	dst := layerDir(store, id)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	// cp -a keeps symlinks, permissions and ownership, which is the point.
	if out, err := exec.Command("cp", "-a", "--", src+"/.", dst).CombinedOutput(); err != nil {
		os.RemoveAll(dst)
		return fmt.Errorf("copying %s: %v: %s", src, err, strings.TrimSpace(string(out)))
	}
	if err := saveImage(store, name, image{Layers: []string{id}}); err != nil {
		os.RemoveAll(dst)
		return err
	}
	fmt.Printf("%s: 1 layer (%s)\n", name, id)
	return nil
}

// listImages prints every image with its layers, bottom first. Two images
// sharing a layer id share that folder on disk.
func listImages(w io.Writer) error {
	store, err := storeDir()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(store, "images"))
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".json"); ok {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		img, err := loadImage(store, n)
		if err != nil {
			fmt.Fprintf(w, "%s: %v\n", n, err)
			continue
		}
		fmt.Fprintln(w, n)
		for i, id := range img.Layers {
			fmt.Fprintf(w, "  layer %d  %s  %s\n", i+1, id, humanSize(layerBytes(layerDir(store, id))))
		}
	}
	return nil
}

// layerBytes adds up file sizes; folders and whiteout markers count as zero.
func layerBytes(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// overlayPlan is what the child needs to mount an image.
type overlayPlan struct {
	Lower  string // layer folders joined with ":", top layer first
	Upper  string // the writable top folder
	Work   string // scratch space overlayfs insists on (same filesystem as Upper)
	Merged string // where the combined view appears; becomes the container's /
}

// prepareOverlay makes the per-container folders. The returned function
// deletes them; the overlay mount itself lives in the child's mount
// namespace and vanishes when the child does. The name has a random part
// because process IDs come round again, and a manager killed with kill -9
// leaves its folder: a later container must not start with those files.
func prepareOverlay(store string, img image, managerPID int) (overlayPlan, func(), error) {
	dir, err := os.MkdirTemp(filepath.Join(store, "containers"), fmt.Sprintf("%d-", managerPID))
	if err != nil {
		return overlayPlan{}, nil, err
	}
	p := overlayPlan{
		Upper:  filepath.Join(dir, "upper"),
		Work:   filepath.Join(dir, "work"),
		Merged: filepath.Join(dir, "merged"),
	}
	cleanup := func() { os.RemoveAll(dir) }
	for _, d := range []string{p.Upper, p.Work, p.Merged} {
		if err := os.Mkdir(d, 0o755); err != nil {
			cleanup()
			return p, nil, err
		}
	}
	var lower []string
	for i := len(img.Layers) - 1; i >= 0; i-- { // overlayfs wants the top layer first
		lower = append(lower, layerDir(store, img.Layers[i]))
	}
	p.Lower = strings.Join(lower, ":")
	return p, cleanup, nil
}

// mountOverlay runs in the child, inside its own mount namespace.
func mountOverlay(p overlayPlan) error {
	opts := "lowerdir=" + p.Lower + ",upperdir=" + p.Upper + ",workdir=" + p.Work
	return syscall.Mount("overlay", p.Merged, "overlay", 0, opts)
}

// dropResolvConf deletes etc/resolv.conf from a finished build's top folder if
// it still says exactly what limpet wrote. The folder's contents are whatever
// the build made of them, and this runs on the host: if etc is now a link to
// /etc, a plain path would lead to the host's own file. os.Root refuses to
// follow links out of the folder. An etc that is empty afterwards stays, since
// the build may have changed its owner or permissions.
func dropResolvConf(upper, written string) error {
	root, err := os.OpenRoot(upper)
	if err != nil {
		return err
	}
	defer root.Close()
	const name = "etc/resolv.conf"
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() {
		return nil // deleted, replaced, or not inside the folder: the build's own doing
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(b) != written {
		return err
	}
	return root.Remove(name)
}

// commitLayer turns a finished build container's top folder into a new layer
// and tags the result. The folder is renamed, not copied, which keeps the
// whiteout markers and costs nothing. Any failure leaves no half-made image.
func commitLayer(store string, from image, tag, upper string, plan netPlan) error {
	// In nat mode the child wrote /etc/resolv.conf into the top folder. That
	// is plumbing for this one run, not part of what was built, so drop it
	// unless the build changed it.
	if plan.Mode == netNAT {
		if err := dropResolvConf(upper, resolvConf(plan.DNS)); err != nil {
			return err
		}
	}
	id := newLayerID()
	if err := os.Rename(upper, layerDir(store, id)); err != nil {
		return fmt.Errorf("saving layer: %w", err)
	}
	img := image{Layers: append(append([]string{}, from.Layers...), id)}
	if err := saveImage(store, tag, img); err != nil {
		os.RemoveAll(layerDir(store, id))
		return err
	}
	fmt.Printf("%s: %d layers (new layer %s)\n", tag, len(img.Layers), id)
	return nil
}
