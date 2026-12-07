//go:build go1.27

package main

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ivanvanderbyl/gotia"
)

// matrixEntryLimit is the most bytes of go test arguments in one entry of
// the job matrix. A job receives its entry in an environment variable,
// which Linux limits to 128 KiB.
const matrixEntryLimit = 100000

// sharding says how `gotia plan` splits a plan across the jobs of a CI
// workflow.
type sharding struct {
	limit      int  // most shards; 0 does not shard
	size       int  // packages in a shard before another one starts
	perPackage bool // one go test invocation per package
}

// matrixEntry is one job of the matrix output.
type matrixEntry struct {
	Shard int `json:"shard"`
	// Args are the go test argument lines of the shard, separated by
	// newlines, for `xargs -r -L1 go test`.
	Args string `json:"args"`
}

// stepOutputs renders a plan as the step outputs of a GitHub Actions or
// Depot CI workflow, one name=value per line. The candidates are the
// packages to split across shards. Notes are for the person reading the log.
func stepOutputs(p *gotia.Plan, candidates []string, sh sharding) (lines, notes []string, err error) {
	lines = []string{
		fmt.Sprintf("run=%t", p.Runs()),
		fmt.Sprintf("full-suite=%t", p.Full != nil),
	}
	if sh.limit <= 0 {
		return lines, nil, nil
	}
	n := gotia.ShardCount(len(candidates), sh.limit, sh.size)
	indexes := make([]int, n)
	entries := make([]matrixEntry, n)
	for i, pkgs := range gotia.Deal(candidates, n) {
		indexes[i] = i
		args := strings.Join(p.Shard(pkgs).Lines(sh.perPackage), "\n")
		if len(args) > matrixEntryLimit {
			// Without the -run filters the shard runs more tests, never
			// fewer.
			notes = append(notes, fmt.Sprintf("shard %d of the matrix is too large to pass to a job with its -run filters, so it runs its packages in full", i))
			whole := &gotia.Plan{Full: &gotia.FullSuite{}}
			args = strings.Join(whole.Shard(pkgs).Lines(false), "\n")
		}
		entries[i] = matrixEntry{Shard: i, Args: args}
	}
	shardMatrix, err := json.Marshal(indexes)
	if err != nil {
		return nil, nil, err
	}
	matrix, err := json.Marshal(struct {
		Include []matrixEntry `json:"include"`
	}{entries})
	if err != nil {
		return nil, nil, err
	}
	lines = append(lines,
		fmt.Sprintf("shard-count=%d", n),
		"shard-matrix="+string(shardMatrix),
		"matrix="+string(matrix),
	)
	return lines, notes, nil
}

// appendOutputs adds the lines to the file that GITHUB_OUTPUT names. The
// workflow runner creates the file and other steps of the job do not write
// it at the same time, so one write keeps the outputs together.
func appendOutputs(file string, lines []string) error {
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(f, strings.Join(lines, "\n")+"\n"); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
