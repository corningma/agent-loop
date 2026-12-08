// Package builtin provides the tool bundle that ships with the framework.
package builtin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/tool"
)

// FSOptions configures the filesystem tools.
type FSOptions struct {
	// Root is the workspace boundary. Every path is resolved and re-checked
	// against it, so neither "../" nor an absolute path can escape.
	Root string
	// MaxBytes caps single-file reads and writes.
	MaxBytes int64
}

func (o FSOptions) maxBytes() int64 {
	if o.MaxBytes > 0 {
		return o.MaxBytes
	}
	return 256 << 10
}

// ResolvePath validates that target stays inside the workspace root.
func ResolvePath(root, target string) (string, error) {
	if root == "" {
		root = "."
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", core.Wrap(core.CodeInternal, err, "resolve workspace root")
	}
	abs, err := filepath.Abs(filepath.Join(absRoot, target))
	if err != nil {
		return "", core.Wrap(core.CodeToolDenied, err, "resolve path %q", target)
	}
	rel, err := filepath.Rel(absRoot, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", core.NewError(core.CodeToolDenied,
			"path %q resolves outside the workspace root", target).
			WithDetails(map[string]any{"root": absRoot, "resolved": abs})
	}
	return abs, nil
}

// ReadFileArgs is the argument struct for fs_read.
type ReadFileArgs struct {
	Path string `json:"path" desc:"Path relative to the workspace root"`
	// Offset is 1-based.
	Offset int `json:"offset,omitempty" desc:"1-based first line" min:"1"`
	Limit  int `json:"limit,omitempty" desc:"Max lines to read (default 400)" min:"1" max:"2000"`
}

// ReadFile returns the fs_read tool.
func ReadFile(opts FSOptions) *tool.Registered {
	return tool.Define(tool.Definition[ReadFileArgs]{
		Name:        "fs_read",
		Description: "Read a UTF-8 text file inside the workspace. Use offset/limit for large files. Returns numbered lines.",
		SideEffect:  tool.SideEffectRead,
		Tags:        []string{"fs"},
		Execute: func(ctx *tool.Context, args ReadFileArgs) (tool.Result, error) {
			abs, err := ResolvePath(opts.Root, args.Path)
			if err != nil {
				return tool.Result{}, err
			}
			info, err := os.Stat(abs)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return tool.Result{Content: fmt.Sprintf("file not found: %s", args.Path), IsError: true}, nil
				}
				return tool.Result{}, core.Wrap(core.CodeToolExecutionError, err, "stat %s", args.Path)
			}
			if info.IsDir() {
				return tool.Result{Content: fmt.Sprintf("%s is a directory; use fs_list", args.Path), IsError: true}, nil
			}
			if info.Size() > opts.maxBytes() {
				return tool.Result{
					Content: fmt.Sprintf("file is %d bytes, above the %d byte limit; use offset/limit", info.Size(), opts.maxBytes()),
					IsError: true,
				}, nil
			}
			data, err := os.ReadFile(abs)
			if err != nil {
				return tool.Result{}, core.Wrap(core.CodeToolExecutionError, err, "read %s", args.Path)
			}

			lines := strings.Split(string(data), "\n")
			offset := args.Offset
			if offset <= 0 {
				offset = 1
			}
			limit := args.Limit
			if limit <= 0 {
				limit = 400
			}
			start := offset - 1
			if start > len(lines) {
				start = len(lines)
			}
			end := start + limit
			if end > len(lines) {
				end = len(lines)
			}

			var b strings.Builder
			for i := start; i < end; i++ {
				fmt.Fprintf(&b, "%d\t%s\n", i+1, lines[i])
			}
			if start == end {
				b.WriteString("(empty)\n")
			}
			return tool.Result{
				Content: b.String(),
				Data: map[string]any{
					"path":       abs,
					"lines":      end - start,
					"totalLines": len(lines),
				},
			}, nil
		},
	})
}

// WriteFileArgs is the argument struct for fs_write.
type WriteFileArgs struct {
	Path    string `json:"path" desc:"Path relative to the workspace root"`
	Content string `json:"content" desc:"Full file content"`
}

// WriteFile returns the fs_write tool.
func WriteFile(opts FSOptions) *tool.Registered {
	return tool.Define(tool.Definition[WriteFileArgs]{
		Name:        "fs_write",
		Description: "Create or overwrite a UTF-8 text file inside the workspace. Creates parent directories.",
		SideEffect:  tool.SideEffectWrite,
		Tags:        []string{"fs"},
		Execute: func(ctx *tool.Context, args WriteFileArgs) (tool.Result, error) {
			abs, err := ResolvePath(opts.Root, args.Path)
			if err != nil {
				return tool.Result{}, err
			}
			if int64(len(args.Content)) > opts.maxBytes() {
				return tool.Result{}, core.NewError(core.CodeToolDenied,
					"content is %d bytes, above the %d byte limit", len(args.Content), opts.maxBytes())
			}
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				return tool.Result{}, core.Wrap(core.CodeToolExecutionError, err, "create parent directory")
			}
			if err := os.WriteFile(abs, []byte(args.Content), 0o644); err != nil {
				return tool.Result{}, core.Wrap(core.CodeToolExecutionError, err, "write %s", args.Path)
			}
			return tool.Result{
				Content: fmt.Sprintf("wrote %d bytes to %s", len(args.Content), args.Path),
				Data:    map[string]any{"path": abs},
			}, nil
		},
	})
}

// ListDirArgs is the argument struct for fs_list.
type ListDirArgs struct {
	Path       string `json:"path,omitempty" desc:"Directory relative to the workspace root (default .)"`
	Recursive  bool   `json:"recursive,omitempty" desc:"Recurse up to 4 levels"`
	MaxEntries int    `json:"maxEntries,omitempty" desc:"Maximum entries to return" min:"1" max:"2000"`
}

// ListDir returns the fs_list tool.
func ListDir(opts FSOptions) *tool.Registered {
	skip := map[string]struct{}{"node_modules": {}, ".git": {}, ".agent-loop": {}, "dist": {}}

	return tool.Define(tool.Definition[ListDirArgs]{
		Name:        "fs_list",
		Description: "List directory entries with type and size. Skips node_modules, .git, dist and .agent-loop.",
		SideEffect:  tool.SideEffectRead,
		Tags:        []string{"fs"},
		Execute: func(ctx *tool.Context, args ListDirArgs) (tool.Result, error) {
			dir := args.Path
			if dir == "" {
				dir = "."
			}
			abs, err := ResolvePath(opts.Root, dir)
			if err != nil {
				return tool.Result{}, err
			}
			max := args.MaxEntries
			if max <= 0 {
				max = 200
			}

			var out []string
			var walk func(string, string, int) error
			walk = func(current, prefix string, depth int) error {
				if len(out) >= max {
					return nil
				}
				entries, err := os.ReadDir(current)
				if err != nil {
					return core.Wrap(core.CodeToolExecutionError, err, "read dir %s", current)
				}
				sort.Slice(entries, func(i, j int) bool {
					if entries[i].IsDir() != entries[j].IsDir() {
						return entries[i].IsDir()
					}
					return entries[i].Name() < entries[j].Name()
				})
				for _, e := range entries {
					if len(out) >= max {
						return nil
					}
					if _, ignored := skip[e.Name()]; ignored {
						continue
					}
					if e.IsDir() {
						out = append(out, prefix+e.Name()+"/")
						if args.Recursive && depth < 4 {
							if err := walk(filepath.Join(current, e.Name()), prefix+e.Name()+"/", depth+1); err != nil {
								return err
							}
						}
						continue
					}
					size := int64(0)
					if info, err := e.Info(); err == nil {
						size = info.Size()
					}
					out = append(out, fmt.Sprintf("%s%s (%db)", prefix, e.Name(), size))
				}
				return nil
			}
			if err := walk(abs, "", 0); err != nil {
				return tool.Result{}, err
			}
			if len(out) == 0 {
				return tool.Result{Content: "(empty directory)", Data: map[string]any{"path": abs, "count": 0}}, nil
			}
			return tool.Result{
				Content: strings.Join(out, "\n"),
				Data:    map[string]any{"path": abs, "count": len(out)},
			}, nil
		},
	})
}

// DeleteFileArgs is the argument struct for fs_delete.
type DeleteFileArgs struct {
	Path string `json:"path" desc:"Path relative to the workspace root"`
}

// DeleteFile returns the fs_delete tool. It refuses directories on purpose.
func DeleteFile(opts FSOptions) *tool.Registered {
	return tool.Define(tool.Definition[DeleteFileArgs]{
		Name:        "fs_delete",
		Description: "Delete a single file inside the workspace. Refuses directories and paths outside the root.",
		SideEffect:  tool.SideEffectDestructive,
		Tags:        []string{"fs", "dangerous"},
		Execute: func(ctx *tool.Context, args DeleteFileArgs) (tool.Result, error) {
			abs, err := ResolvePath(opts.Root, args.Path)
			if err != nil {
				return tool.Result{}, err
			}
			info, err := os.Stat(abs)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return tool.Result{Content: "not found: " + args.Path, IsError: true}, nil
				}
				return tool.Result{}, core.Wrap(core.CodeToolExecutionError, err, "stat %s", args.Path)
			}
			if info.IsDir() {
				return tool.Result{}, core.NewError(core.CodeToolDenied, "refusing to delete a directory: %s", args.Path)
			}
			if err := os.Remove(abs); err != nil {
				return tool.Result{}, core.Wrap(core.CodeToolExecutionError, err, "delete %s", args.Path)
			}
			return tool.Result{Content: "deleted " + args.Path}, nil
		},
	})
}

// FSTools returns the whole filesystem bundle.
func FSTools(opts FSOptions) []*tool.Registered {
	return []*tool.Registered{
		ReadFile(opts),
		WriteFile(opts),
		ListDir(opts),
		DeleteFile(opts),
	}
}
