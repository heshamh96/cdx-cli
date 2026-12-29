package drive

import (
	"context"
	"os"
	"reflect"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"bazil.org/fuse"
	fusefs "bazil.org/fuse/fs"
	rmount "github.com/rclone/rclone/cmd/mount"
	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
)

// mounter mounts as rclone does, but knows which program reads a file.
func (d *Drive) mounter() mountlib.MountFn {
	return func(v *vfs.VFS, mountpoint string, opt *mountlib.Options) (<-chan error, func() error, string, error) {
		if err := mountlib.CheckOverlap(v.Fs(), mountpoint); err != nil {
			return nil, nil, "", err
		}
		if err := mountlib.CheckAllowNonEmpty(mountpoint, opt); err != nil {
			return nil, nil, "", err
		}
		options := []fuse.MountOption{fuse.MaxReadahead(uint32(opt.MaxReadAhead)), fuse.Subtype("rclone"), fuse.FSName(opt.DeviceName)}
		if opt.AsyncRead {
			options = append(options, fuse.AsyncRead())
		}
		c, err := fuse.Mount(mountpoint, options...)
		if err != nil {
			return nil, nil, "", err
		}
		inner := rmount.NewFS(v, opt)
		root := &mounted{FS: inner, d: d, server: fusefs.New(c, nil)}
		// rclone's own code for renames uses it too.
		at := reflect.ValueOf(inner).Elem().FieldByName("server")
		*(**fusefs.Server)(unsafe.Pointer(at.UnsafeAddr())) = root.server
		errs := make(chan error, 1)
		go func() {
			err := root.server.Serve(root)
			if e := c.Close(); err == nil {
				err = e
			}
			errs <- err
		}()
		return errs, func() error { return fuse.Unmount(mountpoint) }, mountpoint, nil
	}
}

type mounted struct {
	*rmount.FS
	d      *Drive
	server *fusefs.Server
}

// Nodes are compared, so these are values: two of the same file are equal.
type (
	folderNode struct {
		*rmount.Dir
		m *mounted
	}
	fileNode struct {
		*rmount.File
		m *mounted
	}
)

func (m *mounted) wrap(n fusefs.Node, err error) (fusefs.Node, error) {
	switch x := n.(type) {
	case *rmount.Dir:
		return folderNode{x, m}, err
	case *rmount.File:
		return fileNode{x, m}, err
	}
	return n, err
}

func (m *mounted) Root() (fusefs.Node, error) { return m.wrap(m.FS.Root()) }

func (f folderNode) Lookup(ctx context.Context, req *fuse.LookupRequest, resp *fuse.LookupResponse) (fusefs.Node, error) {
	return f.m.wrap(f.Dir.Lookup(ctx, req, resp))
}

func (f folderNode) Create(ctx context.Context, req *fuse.CreateRequest, resp *fuse.CreateResponse) (fusefs.Node, fusefs.Handle, error) {
	n, h, err := f.Dir.Create(ctx, req, resp)
	n, err = f.m.wrap(n, err)
	return n, h, err
}

func (f folderNode) Mkdir(ctx context.Context, req *fuse.MkdirRequest) (fusefs.Node, error) {
	return f.m.wrap(f.Dir.Mkdir(ctx, req))
}

func (f folderNode) Symlink(ctx context.Context, req *fuse.SymlinkRequest) (fusefs.Node, error) {
	return f.m.wrap(f.Dir.Symlink(ctx, req))
}

func (f folderNode) Mknod(ctx context.Context, req *fuse.MknodRequest) (fusefs.Node, error) {
	return f.m.wrap(f.Dir.Mknod(ctx, req))
}

func (f folderNode) Rename(ctx context.Context, req *fuse.RenameRequest, to fusefs.Node) error {
	dest, ok := to.(folderNode)
	if !ok {
		return fuse.Errno(syscall.EXDEV)
	}
	if err := f.Dir.Rename(ctx, req, dest.Dir); err != nil {
		return err
	}
	// rclone does this for its own node, which the kernel does not know.
	go func() { _ = f.m.server.InvalidateEntry(dest, req.NewName) }()
	return nil
}

func (f fileNode) Open(ctx context.Context, req *fuse.OpenRequest, resp *fuse.OpenResponse) (fusefs.Handle, error) {
	o, online := f.File.DirEntry().(fs.Object)
	size := f.File.Size()
	kind, p := wants, f.File.Path()
	if req.Flags.IsReadOnly() && req.Flags&fuse.OpenFlags(os.O_TRUNC) == 0 && online && !f.m.d.here(p, 0, size, size) {
		kind = f.m.d.readers.who(ctx, req.Pid)
	}
	if kind == previews {
		fs.Debugf(p, "cdx: no preview of a file that is online only")
		f.m.d.previewLater(p)
		return nil, fuse.Errno(syscall.EACCES)
	}
	h, err := f.File.Open(ctx, req, resp)
	if fh, ok := h.(*rmount.FileHandle); ok && err == nil && kind != wants && size > 0 {
		return &glance{FileHandle: fh, d: f.m.d, o: o, path: p, limit: mayLook(kind, size), whole: kind == manages && size <= lookWhole}, nil
	}
	return h, err
}

// glance is a file opened by a program that may only want to look at it.
type glance struct {
	*rmount.FileHandle
	d     *Drive
	o     fs.Object
	path  string
	limit int64
	whole bool // is read to its end soon, once more than the start is wanted
	mu    sync.Mutex
}

func (g *glance) Read(ctx context.Context, req *fuse.ReadRequest, resp *fuse.ReadResponse) error {
	size := g.o.Size()
	if g.d.here(g.path, req.Offset, int64(req.Size), size) {
		return g.FileHandle.Read(ctx, req, resp)
	}
	if req.Offset < g.limit && min(req.Offset+int64(req.Size), size) <= g.limit {
		g.mu.Lock() // the kernel asks for several pieces at the same time
		defer g.mu.Unlock()
		start, ahead := time.Now(), int64(0)
		if g.whole && req.Offset+int64(req.Size) > lookHead {
			ahead = size
		}
		n, err := g.d.look(ctx, g.o, resp.Data[:req.Size], req.Offset, ahead)
		fs.Debugf(g.path, "cdx: looked at %d bytes at %d in %v: %v", n, req.Offset, time.Since(start), err)
		if err != nil {
			return fuse.Errno(syscall.EIO)
		}
		resp.Data = resp.Data[:n]
		return nil
	}
	// It wants all of it, for example to copy it. The start comes along, so
	// that the file is complete here.
	if head := min(g.limit, req.Offset, size); head > 0 && !g.d.here(g.path, 0, head, size) {
		if _, err := g.Handle.ReadAt(make([]byte, head), 0); err != nil {
			fs.Debugf(g.path, "cdx: the start did not come along: %v", err)
		}
	}
	return g.FileHandle.Read(ctx, req, resp)
}
