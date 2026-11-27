# kcond

kcond answers under which CONFIG_ options the Linux kernel compiles a
file, some of its lines or a change: it evaluates the Kbuild Makefiles
of each architecture build symbolically, reads the `#if` and
`IS_ENABLED()` regions around lines, reads the Kconfig tree to tell which
values a symbol can take, and evaluates the conditions against a
`.config`. It is a Go library with a command line and depends on the
standard library and git (2.31 or later) only.

## Install

    go install github.com/linux-analysis/kcond/cmd/kcond@latest

Or `make build` in a checkout, for `bin/kcond`.

## The tree

A command reads the kernel tree the current directory is in, found the
way git finds a repository, or the one `--tree DIR` names: as checked
out, or at a git revision with `--rev REV`, through git's object store,
so the checkout stays as it is. A checkout is grepped with ripgrep when
it is installed, several times faster than git grep. git inflates objects
with the zlib it links, so a system zlib replaced by zlib-ng's compatible
build (Gentoo: `sys-libs/zlib-ng[compat]`) saves about 13% of the CPU time on a long commit range,
with nothing to set up here. Paths are relative to the current
directory, or to the tree with `--tree`, and name files of the tree. The builds are x86_64, i386,
arm64, arm, powerpc, s390, riscv and loongarch; `--build NAME` reads one
of them, `--config FILE` the one the `.config` is for, and otherwise
every build the tree has. One build of a recent tree takes about a
second to read. Flags may come before or after the command.

## Questions

`cond` gives the condition under which each build compiles a file, or
some of its lines: the Kbuild condition of the file, the `#if` region of
the lines and their AND; with `--config`, whether that holds for the
`.config`:

    $ kcond cond net/ipv4/tcp_ipv4.c:90 net/ipv4/tcp_ipv4.c --rev v6.12 --config .config
    net/ipv4/tcp_ipv4.c:90	x86_64	built	CONFIG_INET && CONFIG_NET	CONFIG_TCP_MD5SIG	CONFIG_INET && CONFIG_NET && CONFIG_TCP_MD5SIG	applies
    net/ipv4/tcp_ipv4.c	x86_64	built	CONFIG_INET && CONFIG_NET	true	CONFIG_INET && CONFIG_NET	applies

A file is `built` under its condition, `unlisted` when no Makefile names
it, and `not built` when it belongs to another architecture or the
build's Kconfig never lets its condition hold, as for
`drivers/block/floppy.c` on arm64, which needs `ARCH_MAY_HAVE_PC_FDC`;
`COMPILE_TEST` counts as off, as production kernels never set it. A
condition leaves out the alternatives that Kconfig never lets hold, as
`CONFIG_SCSI_IBMVFC`, a pseries driver, among the files that include
`include/linux/nvme.h` on x86_64. A macro
a file `#define`s as an integer has that value in its later `#if`s, and a
`.c` file another source `#include`s reads the macros that source
`#define`s first, so `lib/decompress_unxz.c`'s `#ifdef STATIC` holds where
`arch/x86/boot/compressed/misc.c` includes it, and host1x's
`#if HOST1X_HW >= 6` holds in the hardware versions from 6 on. A header
reads a macro that only `.c` and `.S` files `#define`, and no Makefile
passes with `-D`, as undefined where those files do not include it, so
`include/linux/mmzone.h`'s `#ifndef __GENERATING_BOUNDS_H` holds wherever
a source other than `kernel/bounds.c` includes it. A header is
`built` where the files that include it are, directly or through other
headers, each under the condition of its `#include` line: a quoted name
next to the including file, `<name>` through the build's include
directories and the `asm-generic` headers the `generic-y` and
`mandatory-y` lists stand in for, and the headers `-include` flags name;
a file no Makefile names adds nothing. A header no listed file includes,
as a uapi header only userspace reads, or one only generated sources,
linker scripts or boot code read, is a `header`, whose condition is its
region when that names a `CONFIG_` option and unknown otherwise. A
header under `include/` that only files the build never compiles
include is `not built`, as `include/kvm/arm_pmu.h` on x86, which only
arm64's KVM reads. A file
of unknown condition, as such a header or a source no Makefile lists, is
the atom `"unknown(PATH)"` in a condition: no `.config` decides it, so
`"unknown(lib/c.c)" || CONFIG_A` applies with `CONFIG_A` and is unknown
without. An OR drops an option Kconfig lets on only with another of its
terms: `CONFIG_JFFS2_FS || CONFIG_MTD` is `CONFIG_MTD`, as JFFS2 depends
on MTD, and the codec drivers that include `include/sound/soc.h` all go
into `CONFIG_SND && CONFIG_SND_SOC`, which each of them requires. An OR
that the options ANDed with it already settle goes the same way:
`(CONFIG_OF || CONFIG_PCI || CONFIG_USB_SUPPORT) && CONFIG_USB_XHCI_HCD`
is `CONFIG_USB_XHCI_HCD`.

An object `obj-y` lists is linked only where its directory is entered
through `obj-y` too, so under `obj-$(CONFIG_X) += dir/` it needs
`CONFIG_X=y`, while a module is built wherever its directory is entered. A
condition shows that gate, as `CONFIG_X=y && CONFIG_Y` for a bool `Y` or
`(CONFIG_X=y || CONFIG_Y=m)` for a tristate, unless Kconfig settles it: a
tristate `Y` that depends on or selects `X` is `y` only with `X=y`.

`diff` reads commits, or the commits of a range such as a stable update:
the kernel files each one changes, the `#if` region (`#[cfg]` in Rust)
of the changed lines, each file's condition at the commit and the condition of the
whole change; with `--config`, whether the change applies to that
`.config`. `--build`, or `--config` for the build it is for, reads that
one build; without them every build is read, the condition is x86_64's,
and the architectures that may build the change are listed. The commit
line carries the verdict with `--config`, the arch label without it, and
the condition; the file rows follow indented, so `grep -v '^ '` is the
one-line view. The options of the sources a commit changes decide it:
next to a source, a header counts only through its changed lines under a
`CONFIG_` condition of its own, an `#ifdef` or `IS_ENABLED()`, as its
other lines are read wherever the files including it are. Here the
bonding driver's `CONFIG_BONDING` decides, not the drivers that include
`bond_options.h`:

    $ kcond diff 8eb36164d1a6
    8eb36164d1a6	generic	CONFIG_BONDING
      drivers/net/bonding/bond_main.c	built	CONFIG_BONDING	region true	arches x86,arm64,arm,powerpc,s390,riscv,loongarch
      drivers/net/bonding/bond_options.c	built	CONFIG_BONDING	region true	arches x86,arm64,arm,powerpc,s390,riscv,loongarch
      include/net/bond_options.h	built	CONFIG_BONDING || (CONFIG_CHELSIO_T4 && CONFIG_ETHERNET && CONFIG_NET_VENDOR_CHELSIO) || (CONFIG_ETHERNET && CONFIG_MLX5_CORE && CONFIG_NET_VENDOR_MELLANOX) || (CONFIG_ETHERNET && CONFIG_MLXSW_CORE && CONFIG_MLXSW_SPECTRUM && CONFIG_NET_VENDOR_MELLANOX) || CONFIG_INFINIBAND	region true	arches x86,arm64,arm,powerpc,s390,riscv,loongarch
    $ kcond diff v6.12.1..v6.12.2 --config .config | grep -v '^ ' | grep -w applies
    78de864e8af3649b03f905e206e6f06f3aa4c006	applies	true
    cfe3e04e9a5704aac92aaa2b45706850d96af0b9	applies	true
    26cc5063e3c2a5d14f42fe623c9567bd1499fb19	applies	CONFIG_EXT4_FS
    ...

A verdict that rests on header lines alone, of a commit that changes no
source or none that applies, reads `applies (header)`, and JSON keeps
`"verdict": "applies"` with `"by_header": true`. The lines are compiled
into the kernel through the files that include the header, which changes
it less often than a changed source does: a new declaration, or a stub
under `#else`, is compiled wherever the header is read and used nowhere
yet.

A range lists its commits oldest first and reads the Makefiles at its
end; the 815 commits of v6.12.1..v6.12.2 take about 10 seconds with
`--config` and 40 reading every build, the public headers they change
looked up in each. A merge in a range reads as its
own change, the hunks that differ from every parent, as `git show`
prints them, so a clean merge reads `none`; a merge named alone reads as
its diff to its first parent, everything it brings. A commit that
changes only what the build never reads, documentation, selftests,
perf, comments, or a file under `scripts/` that no Makefile and no other
script names, does not apply, with the label `none` and the condition
`false`; one that changes no kernel code but Makefiles, Kconfig, device
trees or the scripts and tools the build runs has no label, and its
condition names those files as unknown. A script is named by its name
without extension, as a whole word: `hostprogs-y += sorttable` names
`scripts/sorttable.c` and `link-vmlinux.sh` names `mksysmap`, while a
semantic patch under `scripts/coccinelle`, which `coccicheck` runs
through a glob, is named by nothing. Next to kernel code these files
name nothing, as the code decides:

    $ kcond diff 2ac7bad110be
    2ac7bad110be		"unknown(arch/arm64/boot/dts/renesas/r9a09g087.dtsi)"

`search` lists the commits of a range whose change passes filters, oldest
first, each with the first changed file that passed and the condition it
passed with. `--config FILE` keeps the commits that apply to the `.config`,
as `diff` would say, the ones it calls unknown left out; `--where COND`
those with a changed line built only where the condition holds, judged
with the Kconfig dependencies, so a `CONFIG_BONDING` line passes `--where
CONFIG_NET`, and the condition may be any formula of options, the
`CONFIG_` prefix optional; `--always` those with a changed file built in
every configuration, its lines read together as in `diff`, so a header
that changes both branches of an `#ifdef` passes; `--arch ARCH` those an
architecture may build and `--label LABEL` those with an arch label,
both reading every build, and alone they print the first file the
architecture, or any, may build, with its condition there; a change no
file of which counts, as a documentation fix `--label none` finds,
prints no file. A filter holds when some changed line passes it, a file
for `--always` and `--arch`, or every one with `--strict`; a btrfs fix
that also changes `fs/inode.c` passes `--where CONFIG_BTRFS_FS` and
fails it with `--strict`. A file counts as it
counts in `diff`'s condition and arch label, so next to a source a header
counts only through its lines under a `CONFIG_` condition. `-q` exits 1
when nothing matches:

    $ kcond search v6.12.1..v6.12.2 --config .config
    78de864e8af3649b03f905e206e6f06f3aa4c006	kernel/sched/core.c	true
    26cc5063e3c2a5d14f42fe623c9567bd1499fb19	fs/ext4/inode.c	CONFIG_EXT4_FS
    ...
    $ kcond search v6.12.1..v6.12.2 --where CONFIG_IPV6
    $ kcond search v6.12.1..v6.12.2 --where 'CONFIG_BTRFS_FS || CONFIG_XFS_FS' --strict
    $ kcond search v6.12.1..v6.12.2 --always --label generic
    $ kcond search v6.12.1..v6.12.2 --config .config | cut -f1 | git log --no-walk --stdin --oneline

A search reads the Makefiles where `diff` does and judges each file from
its Kbuild condition alone when that settles the filters, reading the
`#if` regions of its changed lines otherwise, and stops at the first line
that decides a commit; a file the range's end lacks is read at its commit
afterwards. The 3,266 commits of v7.3-rc1..v7.3-rc7 take 10 seconds with
`--config`, against 20 for `diff`; `--arch` and `--label` read every build
for the commits the other filters keep.

`arches` lists the architectures that may build a file, those where its
condition is unknown and those that always build it, and labels the
set: `generic` when every architecture the tree has may build it, s390
aside, as it has no wireless, Bluetooth or sound; the architecture's
name when only one may; `several` otherwise; `other` when the files are
all under `arch/` of an architecture kcond does not build; `none` when
none may build it. An unknown condition counts as may:

    $ kcond arches drivers/net/bonding/bond_main.c arch/arm64/kernel/smccc-call.S --rev v6.12
    drivers/net/bonding/bond_main.c	arches x86,arm64,arm,powerpc,s390,riscv,loongarch	unknown 	always 
    arch/arm64/kernel/smccc-call.S	arches arm64	unknown 	always arm64
    label: generic

`files` lists the sources one build compiles under the given
directories, the current one by default, with their Kbuild conditions; with `--config`, only those
the `.config` builds, for scoping a static analysis or a coverage run:

    $ kcond files drivers/net/bonding --rev v6.12
    drivers/net/bonding/bond_3ad.c	CONFIG_BONDING
    drivers/net/bonding/bond_alb.c	CONFIG_BONDING
    drivers/net/bonding/bond_debugfs.c	CONFIG_BONDING
    drivers/net/bonding/bond_main.c	CONFIG_BONDING
    drivers/net/bonding/bond_netlink.c	CONFIG_BONDING
    drivers/net/bonding/bond_options.c	CONFIG_BONDING
    drivers/net/bonding/bond_procfs.c	CONFIG_BONDING && CONFIG_PROC_FS
    drivers/net/bonding/bond_sysfs.c	CONFIG_BONDING
    drivers/net/bonding/bond_sysfs_slave.c	CONFIG_BONDING
    $ kcond files net/ipv4 --rev v6.12 --config .config | wc -l
    73

`symbols` tells what a build's Kconfig says about symbols: the values
they can take (`n`, `m`, `y`), whether they can be modules and which
symbols they require, or that the Kconfig has no bool or tristate of the
name; with `--config`, what the `.config` sets them and their
requirements to:

    $ kcond symbols BONDING --rev v6.12 --config .config
    CONFIG_BONDING	x86_64	values nmy	modular true	config n	requires CONFIG_INET=y,CONFIG_NET=y,CONFIG_NETDEVICES=y,CONFIG_NET_CORE=y

`config` reads a `.config`, plain or gzip-compressed, and `eval` tells
whether conditions hold for it: a condition `applies`, is `not
applicable`, or is `unknown` when an atom no `.config` decides, such as
a macro, is left:

    $ kcond config .config
    build: x86_64
    version: 6.12.0
    partial: false
    options: 1704
    $ kcond eval CONFIG_NET CONFIG_BONDING CONFIG_NET=m '"defined(FOO)" && CONFIG_NET' --config .config
    CONFIG_NET	applies
    CONFIG_BONDING	not applicable
    CONFIG_NET=m	not applicable
    "defined(FOO)" && CONFIG_NET	unknown

Conditions are written `CONFIG_A && (CONFIG_B || !CONFIG_C)`; `CONFIG_X=y`
and `CONFIG_X=m` test one tristate value, a bare `CONFIG_X` either. An
option a `.config` does not list is off. `-q` prints nothing and makes
the exit status the answer, 0 when every condition or commit applies and
1 otherwise, so a script can ask `kcond eval -q --config .config
CONFIG_BONDING`; errors exit 2. Every command prints JSON with `--json`.
As text, an OR of more than six alternatives is cut short after its
first five, `CONFIG_A || CONFIG_B || CONFIG_C || CONFIG_D || CONFIG_E ||
... (9 more)`, as the condition of a header names every driver that
includes it; `--full` prints it whole, as JSON always has it.

## Library

```go
import (
	"github.com/linux-analysis/kcond"
	"github.com/linux-analysis/kcond/analysis"
	"github.com/linux-analysis/kcond/builds"
	"github.com/linux-analysis/kcond/dotconfig"
	"github.com/linux-analysis/kcond/gitfs"
	"github.com/linux-analysis/kcond/kernel"
)

tree, err := gitfs.Open(ctx, dir, "v6.12")  // an fs.FS; gitfs.WorkTree reads a checkout
b, ok := builds.NewSession(tree, nil).Build("x86_64") // the Makefile crawl and the Kconfig analysis
f, _ := kernel.FileOf(path)                  // a kernel source or header
fc := b.Eval(f, kcond.Const(true))           // Status, Kbuild, Region
v := b.MayBuild(fc)                          // whether x86_64 may build it
e, err := kcond.Parse("CONFIG_A && !CONFIG_B")
c, err := dotconfig.Read(data)               // Config, Version, Build
t := e.Eval(c.Config)                        // kcond.True, False or Unknown
rs, err := analysis.Diff(ctx, dir, []string{"v6.12.1..v6.12.2"}, analysis.Options{Config: c.Config})
```

The packages build on one another:

- `kcond` is the algebra of conditions, `source` reads the condition of
  each line of a C or Rust file, `kernel` holds what kcond knows of the
  layout of a kernel tree: its architectures and builds, which files are
  kernel sources and headers and which architecture a path belongs to.
- `kconfig` reads a Kconfig tree; its `Theory` says which conditions a
  build's Kconfig allows, always holds or implies. `kbuild` crawls the
  Makefiles of one architecture and finds where a file, header or
  source, is compiled.
- `builds` reads a tree as each architecture builds it: a `Session` gives
  the builds, `Build.Eval` a file's condition in one, `Counted` the lines
  of a file that count in a change, `Term` what a file adds to the
  condition of a change and `Summarize` its arch label.
- `change` reads what a commit changes in each file, and `analysis` the
  commits themselves: `Walk` lists them, `Resolve` crawls each revision
  once for all the files that need it, and `Diff` and `Search` answer as
  the commands of the same names do.

## Development

    make lint   # gofmt and go vet
    make test   # go test -race ./...
    make build  # bin/kcond, with the version of git describe for --version

The module depends on the standard library only; `deps_test.go` checks
it. The tests build small repositories with git;
`kbuild/testdata/kbuild/check.sh` records what the kernel's own Kbuild
makes of the test Makefiles.

## License

MIT, see LICENSE.
