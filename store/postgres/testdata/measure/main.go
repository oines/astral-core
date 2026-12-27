//go:build darwin && cgo

// The exact same driver builds against a pre-Postgres checkout (main.go)
// and the candidate (main.go with or without postgres.go).
package main

/*
#include <libproc.h>
#include <mach/mach_time.h>
#include <sys/resource.h>

static int sample(int pid, struct rusage_info_v2 *usage) {
    return proc_pid_rusage(pid,RUSAGE_INFO_V2,(rusage_info_t*)usage);
}

static unsigned long long cpu(struct rusage_info_v2 *usage) {
    mach_timebase_info_data_t scale;
    mach_timebase_info(&scale);
    return (usage->ri_user_time+usage->ri_system_time)*scale.numer/scale.denom;
}
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/sqlite"
)

var ctx = context.Background()

type resources struct{ CPU, RSS, Read, Written uint64 }

func usage(pid int) resources {
	var u C.struct_rusage_info_v2
	if C.sample(C.int(pid), &u) != 0 {
		panic("proc_pid_rusage")
	}
	return resources{uint64(C.cpu(&u)), uint64(u.ri_resident_size), uint64(u.ri_diskio_bytesread), uint64(u.ri_diskio_byteswritten)}
}
func check(err error) {
	if err != nil {
		panic(err)
	}
}

type wire struct{ Sent, Received, Exchanges uint64 }
type size struct{ Data, WAL, Payloads, References int64 }
type run struct {
	store  core.Store
	sizes  func() size
	wire   func() wire
	close  func()
	dbPIDs []int
}

func openSQLite(dir string) run {
	path := filepath.Join(dir, "core.db")
	st, err := sqlite.Open(path)
	check(err)
	fileSize := func(file string) int64 {
		info, err := os.Stat(file)
		if os.IsNotExist(err) {
			return 0
		}
		check(err)
		return info.Size()
	}
	return run{store: st, wire: func() wire { return wire{} }, sizes: func() size { return size{Data: fileSize(path), WAL: fileSize(path + "-wal")} }, close: func() { check(st.Close()) }}
}

var open = openSQLite

type model struct{ fail bool }

func (*model) Spec() core.ModelSpec {
	return core.ModelSpec{ID: "fixture", ContextWindow: 1000000, MaxOutputTokens: 4096}
}
func (m *model) Stream(_ context.Context, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
	if m.fail {
		m.fail = false
		return core.Reply{}, &core.ModelError{Code: "fixture", Transient: true}
	}
	return core.Reply{Message: core.Message{Role: core.RoleAssistant, Content: core.Text("confirmed"), FinishReason: core.FinishStop}}, nil
}

type sample struct {
	Phase                                               string
	Wall, CPU, Allocated, Live, PeakRSS, Read, Written  uint64
	BackendCPU, BackendRSS, BackendRead, BackendWritten uint64
	size
	wire
}

func (r run) measure(name string, n int, fn func(int)) {
	for i := range n {
		runtime.GC()
		var before, after runtime.MemStats
		var base []resources
		for _, pid := range r.dbPIDs {
			base = append(base, usage(pid))
		}
		self := os.Getpid()
		a := r.wire()
		runtime.ReadMemStats(&before)
		prev := usage(self)
		start := time.Now()
		fn(i)
		wall := time.Since(start)
		curr := usage(self)
		runtime.ReadMemStats(&after)
		b := r.wire()
		v := sample{Phase: name, Wall: uint64(wall), CPU: curr.CPU - prev.CPU, Allocated: after.TotalAlloc - before.TotalAlloc, Read: curr.Read - prev.Read, Written: curr.Written - prev.Written, wire: wire{b.Sent - a.Sent, b.Received - a.Received, b.Exchanges - a.Exchanges}}
		for k, pid := range r.dbPIDs {
			e := usage(pid)
			v.BackendCPU += e.CPU - base[k].CPU
			v.BackendRead += e.Read - base[k].Read
			v.BackendWritten += e.Written - base[k].Written
			if k == 0 {
				v.BackendRSS = e.RSS
			}
		}
		var peak syscall.Rusage
		check(syscall.Getrusage(syscall.RUSAGE_SELF, &peak))
		v.PeakRSS = uint64(peak.Maxrss)
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&after)
		v.Live = after.HeapAlloc
		v.size = r.sizes()
		check(json.NewEncoder(os.Stdout).Encode(v))
	}
}

func main() {
	dir, err := os.MkdirTemp("", "astral-store-measure-")
	check(err)
	defer os.RemoveAll(dir)
	r := open(dir)
	defer r.close()
	m := new(model)
	cfg := core.Config{Model: m, Store: r.store, EstimateTokensReadOnly: func(_ context.Context, _ core.Model, req core.Request) (int, error) {
		return len(req.Messages)*8 + 10000, nil
	}, Retry: core.RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond}, Compaction: core.CompactionPolicy{Disabled: true}}
	session, err := core.NewSession(ctx, cfg, core.SessionOptions{ID: "root"})
	check(err)
	send := func(id string, msg core.Message) {
		a, err := session.Prompt(ctx, core.Input{ID: id, Message: msg})
		check(err)
		_, err = a.Run.Wait(ctx)
		check(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	random := rand.New(rand.NewPCG(1, 2))
	for i := range img.Pix {
		img.Pix[i] = byte(random.Uint32())
	}
	var data bytes.Buffer
	check(png.Encode(&data, img))
	imageResult, err := core.ProcessImage(ctx, data.Bytes(), core.ImageOptions{DisableResize: true, CompressAboveBytes: 1 << 20})
	check(err)
	msg := core.User(strings.Repeat("repeated", 16384))
	msg.Content = append(msg.Content, imageResult.Content...)
	r.measure("seed", 1, func(int) { send("image", msg) })
	r.measure("hot", 20, func(i int) { send(fmt.Sprintf("hot%d", i), core.User("next")) })
	r.measure("retry", 8, func(i int) { m.fail = true; send(fmt.Sprintf("retry%d", i), core.User("retry")) })
	check(session.Close(ctx))
	reopen := func(int) {
		s, err := core.OpenSession(ctx, cfg, "root")
		check(err)
		check(s.Close(ctx))
	}
	if profile := os.Getenv("ASTRAL_STORE_COLD_PROFILE"); profile != "" {
		out, err := os.Create(profile)
		check(err)
		check(pprof.StartCPUProfile(out))
		for i := range 200 {
			reopen(i)
		}
		pprof.StopCPUProfile()
		check(out.Close())
		return
	}
	r.measure("cold", 10, reopen)
	root, err := r.store.LoadState(ctx, "root")
	check(err)
	r.measure("fork", 8, func(i int) {
		for index, name := range []string{"shared", "detached"} {
			mode := core.ForkMode(index)
			_, err := r.store.Fork(ctx, core.ForkRequest{SourceID: "root", SourceRolloutID: root.RolloutID, HeadID: root.Branch.HeadID, TargetID: fmt.Sprint(name, i), Mode: mode})
			check(err)
		}
	})
	profile := os.Getenv("ASTRAL_STORE_ALLOC_PROFILE")
	if profile != "" {
		runtime.MemProfileRate = 1
	}
	r.measure("delete", 8, func(i int) {
		_, err := r.store.(core.BranchDeleter).DeleteBranch(ctx, core.BranchDeleteRequest{SessionID: fmt.Sprint("shared", i)})
		check(err)
		check(r.store.(core.SessionDeleter).DeleteSession(ctx, fmt.Sprint("detached", i)))
	})
	if profile != "" {
		out, err := os.Create(profile)
		check(err)
		check(pprof.Lookup("allocs").WriteTo(out, 0))
		check(out.Close())
		return
	}
	r.measure("batch", 80, func(i int) {
		entries := make([]core.Entry, 128)
		version := root.Version + uint64(i)
		for j := range entries {
			m := core.User("synthetic small body")
			id := fmt.Sprintf("entry-%06d", 128*i+j)
			entries[j] = core.Entry{ID: id, ParentID: root.Branch.HeadID, SessionID: "root", Version: version + 1, Kind: core.EntryMessage, Time: time.Unix(1700000000, 0).UTC(), Message: &m}
			root.Branch.HeadID = id
		}
		_, err := r.store.Commit(ctx, "root", core.Commit{ID: fmt.Sprint("batch", i), ExpectedVersion: version, Entries: entries})
		check(err)
	})
	r.measure("scan", 12, func(int) {
		page, err := r.store.Scan(ctx, root.RolloutID, core.Query{PathHead: root.Branch.HeadID, Limit: 256})
		check(err)
		if len(page.Records) != 256 {
			panic("incomplete history page")
		}
	})
	r.measure("release", 1, func(int) {
		check(r.store.(core.SessionDeleter).DeleteSession(ctx, "root"))
		_, err := r.store.LoadState(ctx, "root")
		if !errors.Is(err, core.ErrNotFound) {
			panic("session survived deletion")
		}
	})
}
