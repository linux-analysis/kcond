package kbuild

import (
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/linux-analysis/kcond"
)

// A .c or .S file a listed source #includes is built with it, under the
// condition of the directive's line, as well as under its own Makefile
// condition.
func TestIncludes(t *testing.T) {
	r := crawl(t, map[string]string{
		"Makefile":              "core-y += kernel/ lib/\ndrivers-y += drivers/ sound/\n",
		"kernel/Makefile":       "obj-y += sched/ bpf/\n",
		"kernel/sched/Makefile": "obj-y += build_policy.o\n",
		"kernel/sched/build_policy.c": `
#include "rt.c"
#ifdef CONFIG_SCHED_CLASS_EXT
# include "ext/ext.c"
#endif
`,
		"kernel/sched/rt.c": "",
		// Chains resolve; the name is looked up next to the including file.
		"kernel/sched/ext/ext.c":  "#include \"idle.c\"\n",
		"kernel/sched/ext/idle.c": "",
		// tools/ is never entered, yet the kernel compiles this file.
		"kernel/bpf/Makefile":       "obj-$(CONFIG_BPF_SYSCALL) += relo_core.o\n",
		"kernel/bpf/relo_core.c":    "#include \"../../tools/lib/bpf/relo_core.c\"\n",
		"tools/lib/bpf/relo_core.c": "",
		// A name not next to the file is looked up in the directories
		// above it, as i915's -I$(src) finds it.
		"drivers/Makefile":         "obj-$(CONFIG_DRM_I915) += i915/\n",
		"drivers/i915/Makefile":    "obj-y += gt/\n",
		"drivers/i915/gt/Makefile": "obj-y += intel_timeline.o\n",
		"drivers/i915/gt/intel_timeline.c": `
#if IS_ENABLED(CONFIG_DRM_I915_SELFTEST)
#include "gt/selftests/mock_timeline.c"
#endif
`,
		"drivers/i915/gt/selftests/mock_timeline.c": "",
		// A listed file another listed unit includes is built under
		// either condition.
		"sound/Makefile":        "obj-$(CONFIG_SND_MSND_PINNACLE) += msnd_pinnacle.o\nobj-$(CONFIG_SND_MSND_CLASSIC) += msnd_classic.o\n",
		"sound/msnd_classic.c":  "#include \"msnd_pinnacle.c\"\n",
		"sound/msnd_pinnacle.c": "",
		"lib/Makefile":          "obj-y += dead.o odd.o\n",
		// Neither a dropped region nor a comment includes a file.
		"lib/dead.c":      "#if 0\n#include \"never.c\"\n#endif\n/*\n#include \"commented.c\"\n*/\n",
		"lib/never.c":     "",
		"lib/commented.c": "",
		// Unbalanced directives leave the include unconditional.
		"lib/odd.c":      "#endif\n#include \"odd_part.c\"\n",
		"lib/odd_part.c": "",
		// Only unlisted files include it, so its condition stays unknown.
		"arch/x86/boot/main.c": "#include \"../../../lib/boot.c\"\n",
		"lib/boot.c":           "",
		// Generated files are not in the tree.
		"lib/table.c": "#include \"generated_table.c\"\n",
	})
	expect(t, r, map[string]string{
		"kernel/sched/rt.c":                         "true",
		"kernel/sched/ext/ext.c":                    "CONFIG_SCHED_CLASS_EXT=y",
		"kernel/sched/ext/idle.c":                   "CONFIG_SCHED_CLASS_EXT=y",
		"tools/lib/bpf/relo_core.c":                 "CONFIG_BPF_SYSCALL",
		"drivers/i915/gt/selftests/mock_timeline.c": "CONFIG_DRM_I915=y && CONFIG_DRM_I915_SELFTEST",
		"sound/msnd_pinnacle.c":                     "CONFIG_SND_MSND_CLASSIC || CONFIG_SND_MSND_PINNACLE",
		"lib/never.c":                               "false",
		"lib/odd_part.c":                            "true",
		"lib/commented.c":                           "",
	})
	if _, st := r.Lookup("lib/boot.c"); st != Unlisted {
		t.Errorf("lib/boot.c: %v, want unlisted", st)
	}
	if got := r.Includes.Targets["lib/boot.c"]; len(got) != 1 || got[0].From != "arch/x86/boot/main.c" {
		t.Errorf("Includes[lib/boot.c] = %v, want arch/x86/boot/main.c", got)
	}
}

// A file another includes reads the macros that file defines before the
// directive, as the boot code defines STATIC for the decompressors in lib/:
// where it is compiled through misc.c STATIC is defined, and where it is
// compiled on its own the atom stays, as a header may define it.
func TestIncludedMacros(t *testing.T) {
	r := crawl(t, map[string]string{
		"Makefile":      "core-y += boot/ lib/\n",
		"boot/Makefile": "obj-y += misc.o\n",
		"boot/misc.c":   "#include <linux/kernel.h>\n#define STATIC static\n#ifdef CONFIG_KXZ\n#include \"../lib/dec.c\"\n#endif\n",
		"lib/Makefile":  "obj-$(CONFIG_DEC) += dec.o\nobj-y += plain.o\n",
		"lib/dec.c":     "#ifdef STATIC\n#include \"xz/crc.c\"\n#endif\n#include <linux/mm.h>\n",
		"lib/xz/crc.c":  "",
		"lib/plain.c":   "",
	})
	static := `("defined(STATIC)" && CONFIG_DEC) || CONFIG_KXZ=y`
	expect(t, r, map[string]string{"lib/dec.c": "CONFIG_DEC || CONFIG_KXZ=y", "lib/xz/crc.c": static})
	for _, c := range []struct{ path, e, want string }{
		{"lib/dec.c", `"defined(STATIC)"`, static},
		{"lib/dec.c", `!"defined(STATIC)"`, `CONFIG_DEC && !"defined(STATIC)"`},
		// Two levels down, through dec.c, which does not define it.
		{"lib/xz/crc.c", `"defined(STATIC)"`, static},
		// Nothing includes plain.c, so the atom is all there is.
		{"lib/plain.c", `"defined(STATIC)"`, `"defined(STATIC)"`},
	} {
		if got := r.Macros(c.path, parse(t, c.e)); !equal(got, parse(t, c.want)) {
			t.Errorf("Macros(%s, %s) = %s, want %s", c.path, c.e, got, c.want)
		}
	}
}

// A comparison of a macro the including file defines as an integer holds
// with its value there, as host1x's debug_hw.c picks the part of each
// hardware version the file including it defines.
func TestIncludedMacroValues(t *testing.T) {
	r := crawl(t, map[string]string{
		"Makefile":           "core-y += hw/\n",
		"hw/Makefile":        "obj-$(CONFIG_H1) += host1x01.o\nobj-$(CONFIG_H6) += host1x06.o\n",
		"hw/host1x01.c":      "#define HOST1X_HW 1\n#include \"debug_hw.c\"\n",
		"hw/host1x06.c":      "#define HOST1X_HW 6\n#include \"debug_hw.c\"\n",
		"hw/debug_hw.c":      "#if HOST1X_HW >= 6\n#include \"debug_hw_1x06.c\"\n#else\n#include \"debug_hw_1x01.c\"\n#endif\n",
		"hw/debug_hw_1x01.c": "",
		"hw/debug_hw_1x06.c": "",
	})
	expect(t, r, map[string]string{"hw/debug_hw_1x01.c": "CONFIG_H1", "hw/debug_hw_1x06.c": "CONFIG_H6"})
	e := parse(t, `"HOST1X_HW >= 6"`)
	if got := r.Macros("hw/debug_hw.c", e); got.String() != "CONFIG_H6" {
		t.Errorf("Macros(debug_hw.c, %s) = %s, want CONFIG_H6", e, got)
	}
}

// A header reads a macro only sources define, and no Makefile with -D, as
// undefined where none of them includes it, as mmzone.h's #ifndef
// __GENERATING_BOUNDS_H holds wherever a source other than bounds.c
// includes it. A macro a header or an included .c file defines, one a
// Makefile names, one no file defines, and one only its includer does,
// keep their atoms. The macros of the regions a crawl is given are grepped
// for at once, the others one at a time.
func TestHeaderSourceMacros(t *testing.T) {
	files := map[string]string{
		"Makefile":               "LINUXINCLUDE := -I$(srctree)/include\ncore-y := kernel/ mm/ kvm/ lib/\n",
		"kernel/Makefile":        "obj-y += bounds.o\n",
		"kernel/bounds.c":        "#define __GENERATING_BOUNDS_H\n#define FLAGGED\n#include <linux/mmzone.h>\n",
		"mm/Makefile":            "obj-$(CONFIG_MM) += a.o\nccflags-y += -DFLAGGED\n",
		"mm/a.c":                 "#include <linux/mmzone.h>\n",
		"include/linux/mmzone.h": "#define HDEF\n",
		"kvm/Makefile":           "obj-$(CONFIG_KVM) += mmu.o\n",
		"kvm/mmu.c":              "#define TMPL\n#include \"tmpl.h\"\n",
		"kvm/tmpl.h":             "",
		"lib/Makefile":           "obj-$(CONFIG_LIB) += outer.o\n",
		"lib/outer.c":            "#include \"inner.c\"\n",
		"lib/inner.c":            "#define INNER\n#include <linux/mmzone.h>\n",
	}
	cases := []struct{ path, e, want string }{
		{"include/linux/mmzone.h", `!"defined(__GENERATING_BOUNDS_H)"`, `CONFIG_LIB || CONFIG_MM || !"defined(__GENERATING_BOUNDS_H)"`},
		{"include/linux/mmzone.h", `"defined(__GENERATING_BOUNDS_H)"`, `"defined(__GENERATING_BOUNDS_H)"`},
		{"include/linux/mmzone.h", `!"defined(HDEF)"`, `!"defined(HDEF)"`},
		{"include/linux/mmzone.h", `!"defined(FLAGGED)"`, `!"defined(FLAGGED)"`},
		{"include/linux/mmzone.h", `!"defined(INNER)"`, `!"defined(INNER)"`},
		{"include/linux/mmzone.h", `!"defined(__OPTIMIZE__)"`, `!"defined(__OPTIMIZE__)"`},
		{"kvm/tmpl.h", `!"defined(TMPL)"`, `!"defined(TMPL)"`},
	}
	var es []*kcond.Expr
	for _, c := range cases {
		es = append(es, parse(t, c.e))
	}
	// Five macros are grepped for, FLAGGED being named after -D.
	for _, given := range []bool{false, true} {
		var regions []*kcond.Expr
		greps := 5
		if given {
			regions, greps = es, 1
		}
		fsys := countGreps{grepTree: grepTree{FS: tree(files), found: []string{"lib/outer.c"}}, n: new(int)}
		r, err := Crawl(fsys, Options{Arch: "x86", Regions: regions})
		if err != nil {
			t.Fatal(err)
		}
		for i, c := range cases {
			if got := r.Macros(c.path, es[i]); !equal(got, parse(t, c.want)) {
				t.Errorf("given %v: Macros(%s, %s) = %s, want %s", given, c.path, c.e, got, c.want)
			}
		}
		if *fsys.n != greps {
			t.Errorf("given %v: %d greps for #defines, want %d", given, *fsys.n, greps)
		}
	}
}

// A header's line under #ifndef __i386__ or a test of BITS_PER_LONG keeps
// the atom of 32-bit code only through the sources an x86-64
// configuration may compile so, as a vDSO's: the sources compiled only
// into the kernel have its word size.
func TestHeaderMixedCode(t *testing.T) {
	r := crawl(t, map[string]string{
		"Makefile":              "LINUXINCLUDE := -I$(srctree)/include\ncore-y := kernel/ lib/vdso/\n",
		"kernel/Makefile":       "obj-$(CONFIG_K) += a.o\n",
		"kernel/a.c":            "#include <linux/both.h>\n#include <linux/konly.h>\n",
		"lib/vdso/Makefile":     "obj-$(CONFIG_VDSO) += v.o\n",
		"lib/vdso/v.c":          "#include <linux/both.h>\n#include <linux/vonly.h>\n",
		"include/linux/both.h":  "",
		"include/linux/konly.h": "",
		"include/linux/vonly.h": "",
	})
	for _, c := range []struct{ path, e, want string }{
		{"include/linux/konly.h", `!"defined(__i386__)" && CONFIG_X86_64`, `CONFIG_K && CONFIG_X86_64`},
		{"include/linux/konly.h", `"BITS_PER_LONG == 32" || !CONFIG_64BIT`, `CONFIG_K && !CONFIG_64BIT`},
		{"include/linux/konly.h", `"defined(__i386__)" && CONFIG_X86_64`, `"defined(__i386__)" && CONFIG_X86_64`},
		{"include/linux/vonly.h", `!"defined(__i386__)" && CONFIG_X86_64`, `!"defined(__i386__)" && CONFIG_X86_64`},
		{"include/linux/both.h", `!"defined(__i386__)" && CONFIG_X86_64`,
			`(CONFIG_K && CONFIG_X86_64) || (CONFIG_VDSO && !"defined(__i386__)" && CONFIG_X86_64)`},
	} {
		if got := r.Macros(c.path, parse(t, c.e)); !equal(got, parse(t, c.want)) {
			t.Errorf("Macros(%s, %s) = %s, want %s", c.path, c.e, got, c.want)
		}
	}
}

// countGreps is a grepTree that counts the greps for #defines (see
// grepDefines).
type countGreps struct {
	grepTree
	n *int
}

func (c countGreps) GrepLines(strs []string, globs ...string) (map[string][]string, error) {
	if slices.Equal(globs, []string{"*.c", "*.S", "*.h"}) && !slices.Contains(strs, "#include") {
		*c.n++
	}
	return c.grepTree.GrepLines(strs, globs...)
}

// Crawl takes the directives it is given instead of scanning the tree.
func TestGivenIncludes(t *testing.T) {
	inc := &Includes{Targets: map[string][]Include{"lib/part.c": {{From: "lib/a.c", Cond: kcond.Var("CONFIG_X", kcond.Enabled)}}}}
	r, err := Crawl(tree(map[string]string{
		"Makefile":     "core-y += lib/\n",
		"lib/Makefile": "obj-y += a.o b.o\n",
		"lib/a.c":      "", "lib/part.c": "",
		"lib/b.c": "#include \"other.c\"\n", "lib/other.c": "",
	}), Options{Arch: "x86", Includes: inc})
	if err != nil {
		t.Fatal(err)
	}
	expect(t, r, map[string]string{"lib/part.c": "CONFIG_X", "lib/other.c": ""})
}

// The modules a Rust crate declares are built with it: mod NAME; names
// NAME.rs or NAME/mod.rs beside a crate root, lib.rs or mod.rs, and under
// foo/ for foo.rs, or the file of its #[path] attribute. #[cfg] attributes
// add their condition. Only declarations at the start of a line count, as
// rustfmt puts module-level items there.
func TestRustModules(t *testing.T) {
	r := crawl(t, map[string]string{
		"Makefile":                "drivers-y += drivers/\ncore-y += rust/\n",
		"drivers/Makefile":        "obj-$(CONFIG_BINDER) += binder/\n",
		"drivers/binder/Makefile": "obj-y += binder.o\nbinder-y := main.o\n",
		"drivers/binder/main.rs": `
//! The crate root.
//!
//! # #[path = "../example.rs"] mod example;
mod node;
#[macro_use]
/// Docs.
pub(crate) mod range;
mod inline {
    mod nested;
}
`,
		"drivers/binder/node.rs":          "mod wrapper;\n#[path = \"freeze.rs\"]\nmod freeze;\n",
		"drivers/binder/node/wrapper.rs":  "",
		"drivers/binder/freeze.rs":        "",
		"drivers/binder/range/mod.rs":     "mod tree;\n",
		"drivers/binder/range/tree.rs":    "",
		"drivers/binder/inline/nested.rs": "",
		"drivers/binder/nested.rs":        "",
		"drivers/example.rs":              "",
		"rust/Makefile":                   "obj-$(CONFIG_RUST) += kernel.o\n$(obj)/kernel.o: $(src)/kernel/lib.rs FORCE\n\t$(call rustc)\n",
		"rust/kernel/lib.rs": `
#[cfg(CONFIG_X)]
pub mod x;
#[cfg(not(CONFIG_Y))] pub mod y;
#[cfg(all(CONFIG_Z = "y", any(CONFIG_A, CONFIG_B = "m"),))]
mod z;
#[cfg(test)]
mod t;
#[cfg(MODULE)]
mod m;
#[cfg(
    CONFIG_W
)]
mod w;
`,
		"rust/kernel/x.rs": "", "rust/kernel/y.rs": "", "rust/kernel/z/mod.rs": "",
		"rust/kernel/t.rs": "", "rust/kernel/m.rs": "", "rust/kernel/w.rs": "",
	})
	expect(t, r, map[string]string{
		"drivers/binder/node.rs":          "CONFIG_BINDER=y",
		"drivers/binder/node/wrapper.rs":  "CONFIG_BINDER=y",
		"drivers/binder/freeze.rs":        "CONFIG_BINDER=y",
		"drivers/binder/range/mod.rs":     "CONFIG_BINDER=y",
		"drivers/binder/range/tree.rs":    "CONFIG_BINDER=y",
		"drivers/binder/inline/nested.rs": "",
		"drivers/binder/nested.rs":        "",
		"drivers/example.rs":              "",
		"rust/kernel/x.rs":                "CONFIG_RUST && CONFIG_X",
		"rust/kernel/y.rs":                "CONFIG_RUST && !CONFIG_Y",
		"rust/kernel/z/mod.rs":            "(CONFIG_A || CONFIG_B=m) && CONFIG_RUST && CONFIG_Z=y",
		"rust/kernel/t.rs":                "false",
		"rust/kernel/m.rs":                `"defined(MODULE)" && CONFIG_RUST`,
		"rust/kernel/w.rs":                "CONFIG_RUST && CONFIG_W",
	})
}

// grepTree is a tree whose Grep finds only the files listed in found and,
// for Rust files, in rust.
type grepTree struct {
	fs.FS
	found, rust []string
}

func (g grepTree) Grep(strs []string, globs ...string) ([]string, error) {
	switch {
	case slices.Equal(strs, []string{`.c"`, `.S"`}) && slices.Equal(globs, []string{"*.c", "*.S"}):
		return g.found, nil
	case slices.Equal(strs, []string{"mod "}) && slices.Equal(globs, []string{"*.rs"}):
		return g.rust, nil
	}
	return nil, fs.ErrInvalid
}

func (g grepTree) GrepLines(strs []string, globs ...string) (map[string][]string, error) {
	out := map[string][]string{}
	err := fs.WalkDir(g.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !slices.ContainsFunc(globs, func(g string) bool { ok, _ := path.Match(g, path.Base(p)); return ok }) {
			return err
		}
		data, err := fs.ReadFile(g.FS, p)
		for _, l := range strings.Split(string(data), "\n") {
			if slices.ContainsFunc(strs, func(s string) bool { return strings.Contains(l, s) }) {
				out[p] = append(out[p], l)
			}
		}
		return err
	})
	return out, err
}

// The directive lines a GrepFS lists give the #include lines and their
// conditions a read of each file would: past a comment the grep's lines
// leave open, an #else after a tab, a guard after comment lines that
// mention #include, a guard with a comment, a continuation followed by
// spaces, a guard after an #include, an #ifndef after one that is not a
// guard, guards opened with #if !defined(X), and a trace header's, ORed
// with defined(TRACE_HEADER_MULTI_READ).
func TestListIncludesGrep(t *testing.T) {
	files := map[string]string{
		"a.c": "#include <a1.h> /* first,\n   second */\n#include <a2.h>\n",
		"b.c": "#ifdef CONFIG_X\n#include <b1.h>\n#\telse\n#include <b2.h>\n#endif\n",
		"c.h": "/*\n * Do not #include this directly.\n */\n#ifndef _C_H\n#define _C_H\n#include <c1.h>\n#endif\n",
		"d.h": "#ifndef _D_H /* guard */\n#define _D_H\n#include <d1.h>\n#endif\n",
		"e.c": "#if defined(CONFIG_A) || \\  \n    defined(CONFIG_B)\n#include <e1.h>\n#endif\n",
		"f.h": "#include <f0.h>\n#ifndef _F_H\n#define _F_H\n#include <f1.h>\n#endif\n",
		"g.h": "#include <g0.h>\n#ifndef __ASSEMBLY__\n#include <g1.h>\n#endif\n",
		"h.h": "#if !defined(_H_H)\n#define _H_H\n#include <h1.h>\n#endif\n",
		"i.h": "#include <i0.h>\n#if !defined(_I_H)\n#define _I_H\n#include <i1.h>\n#endif\n",
		"t.h": "#undef TRACE_SYSTEM\n#define TRACE_SYSTEM t\n#if !defined(_T_H) || defined(TRACE_HEADER_MULTI_READ)\n#define _T_H\n#include <t1.h>\n#endif\n#include <trace/define_trace.h>\n",
	}
	guarded := map[string][]string{
		"f.h": {"f0.h true", "f1.h true"},
		"h.h": {"h1.h true"},
		"i.h": {"i0.h true", "i1.h true"},
		"t.h": {"t1.h true", "trace/define_trace.h true"},
	}
	fsys := grepTree{FS: tree(files)}
	list, err := listIncludes(fsys)
	if err != nil {
		t.Fatal(err)
	}
	for p, data := range files {
		read, err := list.lines(fsys, p)
		if err != nil {
			t.Fatal(err)
		}
		var got, want []string
		for _, l := range read {
			got = append(got, l.name+" "+l.cond.String())
		}
		for _, l := range incLines([]byte(data), p) {
			want = append(want, l.name+" "+l.cond.String())
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
		if g, ok := guarded[p]; ok && !slices.Equal(got, g) {
			t.Errorf("%s, guarded: %q, want %q", p, got, g)
		}
	}
}

// ScanIncludes reads only the files a GrepFS finds.
func TestScanIncludesGrep(t *testing.T) {
	fsys := grepTree{FS: tree(map[string]string{
		"a.c": "#include \"x.c\"\n", "b.S": "#include \"y.S\"\n", "c.c": "#include \"x.c\"\n",
		"x.c": "", "y.S": "", "lib.rs": "mod m;\n", "other.rs": "mod n;\n", "m.rs": "", "n.rs": "",
	}), found: []string{"a.c", "b.S"}, rust: []string{"lib.rs"}}
	inc, err := ScanIncludes(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if got := inc.Targets; len(got) != 3 || len(got["x.c"]) != 1 || got["x.c"][0].From != "a.c" || len(got["y.S"]) != 1 || len(got["m.rs"]) != 1 {
		t.Errorf("ScanIncludes = %v, want x.c from a.c, y.S from b.S and m.rs from lib.rs", inc)
	}
}

// A scan with the listing of the tree finds the #include lines of its .c and
// .S files there, in the forms a directive takes, without a grep of its own.
func TestScanIncludesListed(t *testing.T) {
	fsys := grepTree{FS: tree(map[string]string{
		"a.c": "#include \"x.c\"\n", "b.S": "# include \"y.S\"\n", "c.h": "#include \"x.c\"\n",
		"d.c": "#include <x.h>\n", "e.c": "#\tinclude \"x.c\"\n", "x.c": "", "y.S": "",
	})}
	inc, err := scanIncludes(fsys, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if inc.listed == nil {
		t.Error("the scan left no listing")
	}
	var from []string
	for _, in := range inc.Targets["x.c"] {
		from = append(from, in.From)
	}
	if !slices.Equal(from, []string{"a.c", "e.c"}) || len(inc.Targets) != 2 || len(inc.Targets["y.S"]) != 1 {
		t.Errorf("Targets = %v, want x.c from a.c and e.c, y.S from b.S", inc.Targets)
	}
}

// An #include in code compiled as 16-bit code on x86-64 takes the mixed
// reading of the arch macros around it; one in kernel code the exact one.
func TestIncludeArchMacros(t *testing.T) {
	inc, err := ScanIncludes(tree(map[string]string{
		"arch/x86/realmode/rm/a.S": "#ifdef __i386__\n#include \"b.S\"\n#endif\n",
		"kernel/c.c":               "#ifdef __i386__\n#include \"d.c\"\n#endif\n",
		"arch/x86/realmode/rm/b.S": "", "kernel/d.c": "",
	}))
	if err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{
		"arch/x86/realmode/rm/b.S": `("defined(__i386__)" && CONFIG_X86_64) || CONFIG_X86_32`,
		"kernel/d.c":               "CONFIG_X86_32",
	} {
		if got := inc.Targets[f]; len(got) != 1 || got[0].Cond.String() != want {
			t.Errorf("Includes[%s] = %v, want %s", f, got, want)
		}
	}
}

// A name an #include finds neither next to the including file nor above it
// is looked up in the -I directories of the file's object: libstub
// compiles zboot-decompress-gzip.c with -I$(srctree)/lib/zlib_inflate.
// subdir-ccflags-y reaches the directories below.
func TestIncludeFlags(t *testing.T) {
	r := crawl(t, map[string]string{
		"Makefile":                             "drivers-y := drivers/\n",
		"drivers/Makefile":                     "obj-y += stub/ d/\n",
		"drivers/stub/Makefile":                "lib-$(CONFIG_ZBOOT) += zboot-decompress-gzip.o\nCFLAGS_zboot-decompress-gzip.o += -I$(srctree)/lib/zlib_inflate\n",
		"drivers/stub/zboot-decompress-gzip.c": "#include \"inflate.c\"\n",
		"lib/zlib_inflate/inflate.c":           "",
		"drivers/d/Makefile":                   "obj-y += a.o child/\nccflags-$(CONFIG_F) += -I $(src)/sub\nsubdir-ccflags-y += -I$(srctree)/inc\n",
		"drivers/d/a.c":                        "#include \"part.c\"\n",
		"drivers/d/sub/part.c":                 "",
		"drivers/d/child/Makefile":             "obj-y += b.o\n",
		"drivers/d/child/b.c":                  "#include \"shared.c\"\n#include \"generated.c\"\n",
		"inc/shared.c":                         "",
	})
	expect(t, r, map[string]string{
		"lib/zlib_inflate/inflate.c": "CONFIG_ZBOOT",
		"drivers/d/sub/part.c":       "CONFIG_F=y",
		"inc/shared.c":               "true",
	})
}

// A source compiled with -include of a .c or .S file compiles that file
// too, as the arm64 vDSO does with lib/vdso/gettimeofday.c.
func TestForcedIncludes(t *testing.T) {
	r := crawl(t, map[string]string{
		"Makefile":           "drivers-y := drivers/\n",
		"drivers/Makefile":   "obj-y += d/\n",
		"drivers/d/Makefile": "obj-$(CONFIG_V) += vgtod.o\nCFLAGS_vgtod.o += -O2 -include $(srctree)/lib/vdso/gettimeofday.c -include $(src)/env.h\n",
		"drivers/d/vgtod.c":  "", "drivers/d/env.h": "",
		"lib/vdso/gettimeofday.c": "",
	})
	expect(t, r, map[string]string{"lib/vdso/gettimeofday.c": "CONFIG_V"})
}

// asmHeaders is the part of scripts/Makefile.asm-headers (v6.11) that
// decides the wrappers, and kbuildInclude the line of scripts/Kbuild.include
// it takes the arch's list from.
const (
	asmHeaders = `src := $(srctree)/$(subst /generated,,$(obj))
include $(srctree)/scripts/Kbuild.include
-include $(kbuild-file)
ifneq ($(SRCARCH),um)
include $(srctree)/$(generic)/Kbuild
endif
mandatory-y := $(filter-out $(generated-y), $(mandatory-y))
generic-y   += $(foreach f, $(mandatory-y), $(if $(wildcard $(src)/$(f)),,$(f)))
generic-y   := $(addprefix $(obj)/, $(generic-y))
`
	kbuildInclude = "kbuild-file = $(or $(wildcard $(src)/Kbuild),$(src)/Makefile)\n"
)

// The asm-generic wrappers are those the tree's script generates, by the
// rules of its version: the arch's generic-y; since v5.0 also the
// mandatory-y headers the arch has no file for, less its generated-y, read
// through the arch's include of Kbuild.asm in v5.0 and from the generic
// Kbuild since v5.4; before v5.0, with src passed by the caller, no
// fallback.
func TestWrappers(t *testing.T) {
	base := map[string]string{
		"Makefile":                            "# the script runs for include/generated/uapi/asm too\n",
		"arch/x86/include/asm/Kbuild":         "generic-y += gen.h\ngenerated-y += made.h\n",
		"arch/x86/include/asm/own.h":          "",
		"arch/x86/include/uapi/asm/Kbuild":    "include include/uapi/asm-generic/Kbuild.asm\n",
		"include/uapi/asm-generic/Kbuild.asm": "mandatory-y += poll.h\n",
		"include/asm-generic/Kbuild":          "mandatory-y += man.h own.h made.h\n",
	}
	for _, tc := range []struct {
		version   string
		scripts   map[string]string
		asm, uapi string
	}{
		{"v4.19", map[string]string{"scripts/Makefile.asm-generic": "kbuild-file := $(srctree)/arch/$(SRCARCH)/include/$(src)/Kbuild\n-include $(kbuild-file)\nall: $(patsubst %, $(obj)/%, $(generic-y))\n"},
			"gen.h", ""},
		{"v5.0", map[string]string{"scripts/Makefile.asm-generic": `src := $(subst /generated,,$(obj))
-include $(src)/Kbuild
mandatory-y := $(filter-out $(generated-y), $(mandatory-y))
generic-y   += $(foreach f, $(mandatory-y), $(if $(wildcard $(srctree)/$(src)/$(f)),,$(f)))
generic-y   := $(addprefix $(obj)/, $(generic-y))
`}, "gen.h", "poll.h"},
		{"v6.11", map[string]string{"scripts/Makefile.asm-headers": asmHeaders, "scripts/Kbuild.include": kbuildInclude}, "gen.h man.h", "poll.h"},
	} {
		files := maps.Clone(base)
		maps.Copy(files, tc.scripts)
		fsys := tree(files)
		for dir, want := range map[string]string{"asm": tc.asm, "uapi/asm": tc.uapi} {
			if got := strings.Join(slices.Sorted(maps.Keys(wrapped(fsys, "x86", dir))), " "); got != want {
				t.Errorf("%s: wrapped(%s) = %q, want %q", tc.version, dir, got, want)
			}
		}
	}
}

// A header is built where the files including it are, under the condition
// of each directive's line, through other headers and -I directories, a
// bracketed name through the build's include directories and the
// asm-generic wrappers, and an -include flag's header by the object's
// source or, for LINUXINCLUDE's, by every one; a file the build never
// compiles or no Makefile lists adds nothing, and the header is unlisted
// when no listed file includes it.
func TestHeaders(t *testing.T) {
	files := map[string]string{
		"Makefile":             "LINUXINCLUDE := -I$(srctree)/include -include $(srctree)/include/linux/kconfig.h\ndrivers-y := drivers/\n",
		"drivers/Makefile":     "obj-$(CONFIG_FOO) += foo/\nobj-y += core.o\n",
		"drivers/core.c":       "",
		"drivers/foo/Makefile": "obj-y += a.o s.o\nobj-$(CONFIG_FOO_B) += b.o\nobj-$(CONFIG_FOO_M) += m.o\nccflags-y := -I $(src)/include\n",
		"drivers/foo/a.c":      "#include \"foo.h\"\n#include <bar.h>\n#include \"x.h\"\n#include <linux/pub.h>\n#include <asm/gen.h>\n#include <asm/own.h>\n#include <asm/asmh.h>\n",
		"drivers/foo/b.c":      "#ifdef CONFIG_FOO_X\n#include \"foo.h\"\n#include <linux/u.h>\n#endif\n",
		"drivers/foo/m.c":      "#include \"mod.h\"\n#include <asm/man.h>\n",
		"drivers/foo/s.S":      "#include <asm/asmh.h>\n#include <asm/sonly.h>\n",
		// foo.h includes sub.h; x.h and y.h include each other.
		"drivers/foo/foo.h": "#include \"sub/sub.h\"\n", "drivers/foo/sub/sub.h": "",
		"drivers/foo/x.h": "#include \"y.h\"\n", "drivers/foo/y.h": "#include \"x.h\"\n",
		"drivers/foo/include/bar.h": "", "drivers/foo/mod.h": "",
		// Nothing includes orphan.h, a file the build never compiles
		// includes tools.h, an unlisted source odd.h.
		"drivers/foo/orphan.h": "",
		"drivers/foo/tools.h":  "", "tools/t.c": "#include \"../drivers/foo/tools.h\"\n",
		"drivers/foo/odd.h": "", "drivers/foo/unlisted.c": "#include \"odd.h\"\n#include \"foo.h\"\n#include <linux/both.h>\n",
		// Only arm64 reads kvm.h, and vgic.h through its own kvm_host.h,
		// which nothing x86 includes. both.h has the unlisted source too,
		// and armonly.h is not under include/.
		"arch/arm64/kvm/pmu.c":              "#include <kvm/kvm.h>\n#include <linux/both.h>\n#include \"../../../drivers/foo/armonly.h\"\n",
		"arch/arm64/include/asm/kvm_host.h": "#include <kvm/vgic.h>\n",
		"include/kvm/kvm.h":                 "", "include/kvm/vgic.h": "", "include/linux/both.h": "", "drivers/foo/armonly.h": "",
		// Public headers: pub.h includes pub2.h; gen.h is generic-y, man.h
		// mandatory-y without an x86 header, own.h mandatory-y shadowed by
		// x86's own; u.h is uapi; asmh.h includes conly.h for C units
		// only; sonly.h is included by assembly only, so the conly2.h it
		// includes for C units is never compiled; kconfig.h comes from
		// LINUXINCLUDE.
		"include/linux/pub.h": "#include <linux/pub2.h>\n", "include/linux/pub2.h": "",
		"include/linux/kconfig.h":      "",
		"arch/x86/include/asm/Kbuild":  "generic-y += gen.h\n",
		"include/asm-generic/Kbuild":   "mandatory-y += man.h own.h\n",
		"scripts/Makefile.asm-headers": asmHeaders, "scripts/Kbuild.include": kbuildInclude,
		"include/asm-generic/gen.h": "", "include/asm-generic/man.h": "", "include/asm-generic/own.h": "",
		"arch/x86/include/asm/own.h":   "",
		"include/uapi/linux/u.h":       "",
		"arch/x86/include/asm/asmh.h":  "#ifndef __ASSEMBLY__\n#include <linux/conly.h>\n#endif\n",
		"include/linux/conly.h":        "",
		"arch/x86/include/asm/sonly.h": "#ifndef __ASSEMBLY__\n#include <linux/conly2.h>\n#endif\n",
		"include/linux/conly2.h":       "",
	}
	// The crawl lists the #include lines when a header is to be looked
	// up, and only then.
	for _, lookups := range [][]string{{"drivers/foo/foo.h"}, {"include/linux/pub.h", "drivers/foo/a.c"}, {"drivers/foo/a.c"}, nil} {
		r, err := Crawl(tree(files), Options{Arch: "x86", Lookups: lookups})
		if err != nil {
			t.Fatal(err)
		}
		if listed, want := r.Includes.listed != nil, lookups != nil && lookups[0] != "drivers/foo/a.c"; listed != want {
			t.Errorf("Crawl with Lookups %q listed the #include lines: %v, want %v", lookups, listed, want)
		}
	}
	r := crawl(t, files)
	expect(t, r, map[string]string{
		"drivers/foo/foo.h":            "(CONFIG_FOO && CONFIG_FOO_B=m && CONFIG_FOO_X=y) || CONFIG_FOO=y",
		"drivers/foo/sub/sub.h":        "(CONFIG_FOO && CONFIG_FOO_B=m && CONFIG_FOO_X=y) || CONFIG_FOO=y",
		"drivers/foo/include/bar.h":    "CONFIG_FOO=y",
		"drivers/foo/x.h":              "CONFIG_FOO=y",
		"drivers/foo/y.h":              "CONFIG_FOO=y",
		"drivers/foo/mod.h":            "CONFIG_FOO && (CONFIG_FOO=y || CONFIG_FOO_M=m) && CONFIG_FOO_M",
		"include/linux/pub.h":          "CONFIG_FOO=y",
		"include/linux/pub2.h":         "CONFIG_FOO=y",
		"include/asm-generic/gen.h":    "CONFIG_FOO=y",
		"include/asm-generic/man.h":    "CONFIG_FOO && (CONFIG_FOO=y || CONFIG_FOO_M=m) && CONFIG_FOO_M",
		"arch/x86/include/asm/own.h":   "CONFIG_FOO=y",
		"include/uapi/linux/u.h":       "CONFIG_FOO && (CONFIG_FOO=y || CONFIG_FOO_B=m) && CONFIG_FOO_B && CONFIG_FOO_X=y",
		"arch/x86/include/asm/asmh.h":  "CONFIG_FOO=y",
		"include/linux/conly.h":        "CONFIG_FOO=y",
		"arch/x86/include/asm/sonly.h": "CONFIG_FOO=y",
		"include/linux/conly2.h":       "false",
		"include/linux/kconfig.h":      "true",
	})
	for _, p := range []string{"drivers/foo/orphan.h", "drivers/foo/tools.h", "drivers/foo/odd.h", "include/asm-generic/own.h",
		"include/linux/both.h", "drivers/foo/armonly.h"} {
		if _, st := r.Lookup(p); st != Unlisted {
			t.Errorf("%s: %v, want Unlisted", p, st)
		}
	}
	// A header under include/ that only another architecture reads is not
	// built, asked first or after the header that includes it.
	if _, st := r.Lookup("arch/arm64/include/asm/kvm_host.h"); st != Unlisted {
		t.Errorf("arm64's kvm_host.h: %v, want Unlisted", st)
	}
	for _, p := range []string{"include/kvm/kvm.h", "include/kvm/vgic.h", "include/kvm/kvm.h"} {
		if _, st := r.Lookup(p); st != NotBuilt {
			t.Errorf("%s: %v, want NotBuilt", p, st)
		}
	}
	// A header is built into a module where the sources including it are.
	builtin, module := r.Module("drivers/foo/mod.h")
	if got := builtin.String() + " / " + module.String(); got != "CONFIG_FOO=y && CONFIG_FOO_M=y / CONFIG_FOO && CONFIG_FOO_M=m" {
		t.Errorf("Module(mod.h) = %s", got)
	}
}
