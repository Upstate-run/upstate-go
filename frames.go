package upstate

import (
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
)

const maxFrames = 40

// frame is one backtrace frame of the wire format, innermost first.
type frame struct {
	Path  string `json:"path"`
	Line  int    `json:"line,omitempty"`
	Fn    string `json:"fn,omitempty"`
	InApp bool   `json:"in_app"`
}

// moduleInfo tells application code from dependencies and the standard library.
type moduleInfo struct {
	main string   // the main module path: functions under it are in-app
	root string   // optional absolute source root, for builds without -trimpath
	cwd  string   // working directory, the fallback root of the main package
	deps []string // dependency module paths, longest first
}

func newModuleInfo(main, root string) moduleInfo {
	m := moduleInfo{main: main, root: strings.TrimRight(root, "/")}
	if info, ok := debug.ReadBuildInfo(); ok {
		if m.main == "" {
			m.main = info.Main.Path
		}
		for _, dep := range info.Deps {
			m.deps = append(m.deps, dep.Path)
		}
		sort.Slice(m.deps, func(i, j int) bool { return len(m.deps[i]) > len(m.deps[j]) })
	}
	if cwd, err := os.Getwd(); err == nil {
		m.cwd = strings.TrimRight(cwd, "/")
	}
	return m
}

// frames converts program counters to frames, innermost first. With fromPanic the frames up
// to and including runtime.gopanic (and the runtime's own panic helpers) are dropped, so the
// first frame is the code that panicked.
func (m moduleInfo) frames(pcs []uintptr, fromPanic bool) []frame {
	if len(pcs) == 0 {
		return nil
	}
	var all []runtime.Frame
	iter := runtime.CallersFrames(pcs)
	for {
		f, more := iter.Next()
		if f.Function != "" || f.File != "" {
			all = append(all, f)
		}
		if !more {
			break
		}
	}
	if fromPanic {
		// Without runtime.gopanic the stack is not a panic's (a framework recovered it earlier
		// and reports later), so it says nothing about the cause: send no frames.
		found := false
		for i, f := range all {
			if f.Function == "runtime.gopanic" {
				all = all[i+1:]
				found = true
				break
			}
		}
		if !found {
			all = nil
		}
		for len(all) > 0 && strings.HasPrefix(all[0].Function, "runtime.") {
			all = all[1:]
		}
	}
	out := make([]frame, 0, min(len(all), maxFrames))
	for _, f := range all {
		if f.Function == "runtime.goexit" || f.Function == "runtime.main" {
			continue
		}
		out = append(out, m.frame(f))
		if len(out) == maxFrames {
			break
		}
	}
	return out
}

func (m moduleInfo) frame(f runtime.Frame) frame {
	pkg, short := splitFunction(f.Function)
	inApp := m.inApp(pkg)
	out := frame{Fn: keepPrintable(short, 200), InApp: inApp}
	if f.Line > 0 && f.Line <= 10_000_000 {
		out.Line = f.Line
	}
	if inApp {
		out.Path = keepPrintable(m.relative(f.File, pkg), maxPathBytes)
	} else {
		out.Path = keepPrintable("gem:"+m.dependency(pkg), maxPathBytes)
	}
	if out.Path == "" {
		out.Path = "unknown"
	}
	return out
}

func (m moduleInfo) inApp(pkg string) bool {
	if pkg == "main" {
		return true
	}
	return m.main != "" && (pkg == m.main || strings.HasPrefix(pkg, m.main+"/"))
}

// dependency names the module a package belongs to: a go.mod dependency, "std" for the
// standard library, else the package path.
func (m moduleInfo) dependency(pkg string) string {
	for _, dep := range m.deps {
		if pkg == dep || strings.HasPrefix(pkg, dep+"/") {
			return dep
		}
	}
	first, _, _ := strings.Cut(pkg, "/")
	if !strings.Contains(first, ".") {
		return "std"
	}
	return pkg
}

// relative gives an in-app file a path relative to the module root, so no build-host
// directory is sent.
func (m moduleInfo) relative(file, pkg string) string {
	switch {
	case file == "":
		return "unknown"
	case m.root != "" && strings.HasPrefix(file, m.root+"/"):
		return file[len(m.root)+1:]
	case m.main != "" && strings.HasPrefix(file, m.main+"/"): // built with -trimpath
		return file[len(m.main)+1:]
	}
	if m.main != "" && strings.HasPrefix(pkg, m.main+"/") {
		dir := "/" + pkg[len(m.main)+1:] + "/"
		if i := strings.LastIndex(file, dir); i >= 0 {
			return file[i+1:]
		}
	}
	if m.cwd != "" && strings.HasPrefix(file, m.cwd+"/") {
		return file[len(m.cwd)+1:]
	}
	return file[strings.LastIndex(file, "/")+1:]
}

// splitFunction splits "github.com/acme/app/web.(*Server).Get" into the package path and
// "web.(*Server).Get". The linker escapes dots in the last path element as %2e.
func splitFunction(name string) (pkg, short string) {
	slash := strings.LastIndex(name, "/")
	dot := strings.Index(name[slash+1:], ".")
	if dot < 0 {
		return name, name
	}
	pkg = name[:slash+1+dot]
	short = name[slash+1:]
	pkg = strings.ReplaceAll(pkg, "%2e", ".")
	short = strings.ReplaceAll(short, "%2e", ".")
	return pkg, short
}
