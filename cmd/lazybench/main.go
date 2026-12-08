// Command lazybench reads PDFs in up to three modes and reports time and memory for each.
//
// It exists to compare the experimental LazyStreams and LazyObjects flags with the stock read.
// Peak memory is a per-process figure, so lazybench runs itself once per file and mode.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

var modes = []string{"eager", "streams", "objects"}

const rowFormat = "  %-8s %9s %9s %9s %17s %8s %8s %6s  %s\n"

// peakRSSMB returns the process's peak resident memory in MB.
func peakRSSMB() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return -1
	}
	// Maxrss is bytes on macOS and kilobytes on Linux.
	if runtime.GOOS == "darwin" {
		return int64(ru.Maxrss) >> 20
	}
	return int64(ru.Maxrss) >> 10
}

func fail(step string, err error) {
	fmt.Fprintf(os.Stderr, "%s: %v\n", step, err)
	os.Exit(1)
}

// contentStreams returns the stream dicts a page's Contents entry names.
func contentStreams(ctx *model.Context, d types.Dict) ([]types.StreamDict, error) {
	o, err := ctx.Dereference(d["Contents"])
	if err != nil || o == nil {
		return nil, err
	}
	if sd, ok := o.(types.StreamDict); ok {
		return []types.StreamDict{sd}, nil
	}
	arr, _ := o.(types.Array)
	var sds []types.StreamDict
	for _, e := range arr {
		o, err := ctx.Dereference(e)
		if err != nil {
			return nil, err
		}
		if sd, ok := o.(types.StreamDict); ok {
			sds = append(sds, sd)
		}
	}
	return sds, nil
}

type pageStats struct {
	pages       int
	largestPage int
	largestMB   int64
}

// walk visits every page and its content stream dicts without loading stream bytes.
func walk(c context.Context, ctx *model.Context) (pageStats, error) {
	var st pageStats
	if err := ctx.EnsurePageCount(); err != nil {
		return st, err
	}
	st.pages = ctx.PageCount
	var largest int64
	for p := 1; p <= ctx.PageCount; p++ {
		d, _, _, err := ctx.PageDict(c, p, false)
		if err != nil {
			return st, fmt.Errorf("page %d: %w", p, err)
		}
		sds, err := contentStreams(ctx, d)
		if err != nil {
			return st, fmt.Errorf("page %d: %w", p, err)
		}
		var pageBytes int64
		for _, sd := range sds {
			if sd.StreamLength != nil {
				pageBytes += *sd.StreamLength
			}
		}
		if pageBytes > largest {
			largest, st.largestPage = pageBytes, p
		}
	}
	st.largestMB = largest >> 20
	return st, nil
}

func configuration(mode string) *model.Configuration {
	conf := model.NewDefaultConfiguration()
	conf.LazyStreams = mode != "eager"
	conf.LazyObjects = mode == "objects"
	return conf
}

func write(c context.Context, ctx *model.Context, out string) error {
	o, err := os.Create(out)
	if err != nil {
		return err
	}
	defer o.Close()
	w := bufio.NewWriterSize(o, 1<<20)
	if err := api.WriteContext(c, ctx, w); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return o.Close()
}

// measure reads one file in one mode and prints one table row. It reports whether every step succeeded.
func measure(mode, in, out string) bool {
	failed := func(step string, err error) bool {
		fmt.Printf("  %-8s FAILED at %s: %v\n", mode, step, err)
		return false
	}
	ms := func(d time.Duration) string { return fmt.Sprintf("%dms", d.Milliseconds()) }

	f, err := os.Open(in)
	if err != nil {
		return failed("open", err)
	}
	defer f.Close()

	c := context.Background()
	start := time.Now()
	ctx, err := api.ReadContext(c, f, configuration(mode))
	if err != nil {
		return failed("read", err)
	}
	read := time.Since(start)

	st, err := walk(c, ctx)
	if err != nil {
		return failed("walk", err)
	}
	walked := time.Since(start)

	// Count before the write, which parses whatever is still unparsed.
	parsed := 0
	var held int64
	for _, e := range ctx.Table {
		if e.Object == nil {
			continue
		}
		parsed++
		if sd, ok := e.Object.(types.StreamDict); ok {
			held += int64(len(sd.Raw))
		}
	}
	total := len(ctx.Table)

	wrote := "-"
	if out != "" {
		if err := write(c, ctx, out); err != nil {
			return failed("write", err)
		}
		wrote = ms(time.Since(start))
	}

	fmt.Printf(rowFormat, mode, ms(read), ms(walked), wrote,
		fmt.Sprintf("%d/%d", parsed, total), fmt.Sprintf("%dMB", held>>20), fmt.Sprintf("%dMB", peakRSSMB()),
		fmt.Sprint(st.pages), fmt.Sprintf("p%d %dMB", st.largestPage, st.largestMB))
	return true
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: lazybench [-mode all|eager|streams|objects] [-outdir dir] file.pdf...")
	flag.PrintDefaults()
}

func main() {
	mode := flag.String("mode", "all", "all, eager (stock read), streams (LazyStreams), or objects (LazyStreams and LazyObjects)")
	outDir := flag.String("outdir", "", "also write each PDF to this directory, as <name>.<mode>.pdf")
	child := flag.Bool("child", false, "internal: measure one file in one mode in this process")
	out := flag.String("out", "", "internal: output path for -child")
	flag.Usage = usage
	flag.Parse()

	run := modes
	if *mode != "all" {
		run = []string{*mode}
		if *mode != "eager" && *mode != "streams" && *mode != "objects" {
			usage()
			os.Exit(2)
		}
	}
	if flag.NArg() == 0 {
		usage()
		os.Exit(2)
	}

	if *child {
		if !measure(*mode, flag.Arg(0), *out) {
			os.Exit(1)
		}
		return
	}

	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *outDir != "" {
		if err := os.MkdirAll(*outDir, 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	failures := 0
	for _, in := range flag.Args() {
		size := "?"
		if fi, err := os.Stat(in); err == nil {
			size = fmt.Sprintf("%dMB", fi.Size()>>20)
		}
		fmt.Printf("%s (%s)\n", in, size)
		fmt.Printf(rowFormat, "mode", "read", "walked", "wrote", "objects parsed", "held", "peakRSS", "pages", "largest page content")
		for _, m := range run {
			args := []string{"-child", "-mode", m}
			if *outDir != "" {
				name := strings.TrimSuffix(filepath.Base(in), filepath.Ext(in))
				args = append(args, "-out", filepath.Join(*outDir, name+"."+m+".pdf"))
			}
			cmd := exec.Command(self, append(args, in)...)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				failures++
				// A child that printed its own FAILED row exits 1; anything else died without one.
				if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
					fmt.Printf("  %-8s FAILED: %v\n", m, err)
				}
			}
		}
		fmt.Println()
	}
	if failures > 0 {
		fmt.Printf("%d run(s) failed\n", failures)
		os.Exit(1)
	}
}
