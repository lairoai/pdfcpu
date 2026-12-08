// Command lazybench reads a PDF in one of three modes and reports time and memory.
//
// It exists to compare the experimental LazyStreams and LazyObjects flags with the stock read.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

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

// walk visits every page and its content stream dicts without loading stream bytes.
func walk(c context.Context, ctx *model.Context) error {
	if err := ctx.EnsurePageCount(); err != nil {
		return err
	}
	var encoded, largest int64
	largestPage := 0
	for p := 1; p <= ctx.PageCount; p++ {
		d, _, _, err := ctx.PageDict(c, p, false)
		if err != nil {
			return fmt.Errorf("page %d: %w", p, err)
		}
		sds, err := contentStreams(ctx, d)
		if err != nil {
			return fmt.Errorf("page %d: %w", p, err)
		}
		var pageBytes int64
		for _, sd := range sds {
			if sd.StreamLength != nil {
				pageBytes += *sd.StreamLength
			}
		}
		encoded += pageBytes
		if pageBytes > largest {
			largest, largestPage = pageBytes, p
		}
	}
	fmt.Printf("walk:  pages=%d contentEncoded=%dMB largestPage=%d (%dMB encoded)\n",
		ctx.PageCount, encoded>>20, largestPage, largest>>20)
	return nil
}

func report(label string, start time.Time, ctx *model.Context) {
	parsed, streams := 0, 0
	var raw int64
	for _, e := range ctx.Table {
		if e.Object == nil {
			continue
		}
		parsed++
		if sd, ok := e.Object.(types.StreamDict); ok {
			streams++
			raw += int64(len(sd.Raw))
		}
	}
	fmt.Printf("%s elapsed=%v objectsParsed=%d/%d streams=%d streamBytesHeld=%dMB peakRSS=%dMB\n",
		label, time.Since(start).Round(time.Millisecond), parsed, len(ctx.Table), streams, raw>>20, peakRSSMB())
}

func main() {
	mode := flag.String("mode", "eager", "eager (stock read), streams (LazyStreams), or objects (LazyStreams and LazyObjects)")
	out := flag.String("out", "", "also write the PDF to this path")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: lazybench [-mode eager|streams|objects] [-out file.pdf] in.pdf")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}

	conf := model.NewDefaultConfiguration()
	switch *mode {
	case "eager":
	case "streams":
		conf.LazyStreams = true
	case "objects":
		conf.LazyStreams = true
		conf.LazyObjects = true
	default:
		flag.Usage()
		os.Exit(2)
	}

	f, err := os.Open(flag.Arg(0))
	if err != nil {
		fail("open", err)
	}
	defer f.Close()

	c := context.Background()
	start := time.Now()
	ctx, err := api.ReadContext(c, f, conf)
	if err != nil {
		fail("read", err)
	}
	report("read: ", start, ctx)

	if err := walk(c, ctx); err != nil {
		fail("walk", err)
	}
	report("walked", start, ctx)

	if *out == "" {
		return
	}
	o, err := os.Create(*out)
	if err != nil {
		fail("create", err)
	}
	w := bufio.NewWriterSize(o, 1<<20)
	if err := api.WriteContext(c, ctx, w); err != nil {
		fail("write", err)
	}
	if err := w.Flush(); err != nil {
		fail("write", err)
	}
	if err := o.Close(); err != nil {
		fail("write", err)
	}
	report("wrote ", start, ctx)
}
