//go:build go1.27

package testjson

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
)

type Event struct {
	Time        time.Time `json:"Time,omitzero"`
	Action      string    `json:"Action"`
	Package     string    `json:"Package,omitzero"`
	Test        string    `json:"Test,omitzero"`
	Elapsed     float64   `json:"Elapsed,omitzero"`
	Output      string    `json:"Output,omitzero"`
	OutputType  string    `json:"OutputType,omitzero"`
	FailedBuild string    `json:"FailedBuild,omitzero"`
}

type AssertionSite struct {
	Test     string   `json:"test"`
	Location string   `json:"location,omitzero"`
	Messages []string `json:"messages"`
	Fallback bool     `json:"fallback_raw,omitzero"`
}

type RunSummary struct {
	PassedTests    map[string]float64
	FailedTests    map[string]*AssertionSite
	FailedPackages map[string]string
	LeakedStacks   []string
	TotalElapsed   float64
}

var fileLineRe = regexp.MustCompile(`([a-zA-Z0-9_./-]+\.go:\d+):`)

const LeakMarkerPrefix = "GOTIA_GOROUTINE_LEAK_DETECTED:"

func ParseStream(r io.Reader) (*RunSummary, error) {
	sum := &RunSummary{
		PassedTests:    make(map[string]float64),
		FailedTests:    make(map[string]*AssertionSite),
		FailedPackages: make(map[string]string),
	}

	type testBuf struct {
		errBlocks []string
		curBlock  strings.Builder
		rawNonFrm []string
		inLeak    bool
		leakBuf   strings.Builder
	}
	buffers := make(map[string]*testBuf)
	getBuf := func(key string) *testBuf {
		b, ok := buffers[key]
		if !ok {
			b = &testBuf{}
			buffers[key] = b
		}
		return b
	}
	flushBlock := func(b *testBuf) {
		if b.curBlock.Len() > 0 {
			b.errBlocks = append(b.errBlocks, strings.TrimRight(b.curBlock.String(), "\n"))
			b.curBlock.Reset()
		}
	}

	dec := jsontext.NewDecoder(r)
	for {
		var ev Event
		if err := json.UnmarshalDecode(dec, &ev); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return sum, err
		}

		key := ev.Package + "::" + ev.Test

		switch ev.Action {
		case "output":
			if ev.Test == "" {
				continue
			}
			b := getBuf(key)

			if strings.Contains(ev.Output, LeakMarkerPrefix) {
				b.inLeak = true
			}
			if b.inLeak && ev.OutputType != "frame" {
				b.leakBuf.WriteString(ev.Output)
			}

			switch ev.OutputType {
			case "error":
				flushBlock(b)
				b.curBlock.WriteString(strings.TrimLeft(ev.Output, " \t"))
			case "error-continue":
				b.curBlock.WriteString(ev.Output)
			case "frame":
				flushBlock(b)
			default:
				flushBlock(b)
				if len(b.rawNonFrm) < 25 {
					b.rawNonFrm = append(b.rawNonFrm, strings.TrimRight(ev.Output, "\n"))
				}
			}

		case "pass":
			if ev.Test != "" {
				sum.PassedTests[key] = ev.Elapsed
			} else {
				sum.TotalElapsed += ev.Elapsed
			}

		case "fail":
			if ev.Test == "" {
				reason := ev.FailedBuild
				if reason == "" {
					reason = "package_level_fail_or_panic"
				}
				sum.FailedPackages[ev.Package] = reason
				sum.TotalElapsed += ev.Elapsed
				continue
			}

			b := getBuf(key)
			flushBlock(b)

			if b.inLeak {
				sum.LeakedStacks = append(sum.LeakedStacks, strings.TrimSpace(b.leakBuf.String()))
			}

			site := &AssertionSite{Test: ev.Test}
			if len(b.errBlocks) > 0 {
				site.Messages = b.errBlocks
				if m := fileLineRe.FindStringSubmatch(b.errBlocks[0]); len(m) == 2 {
					site.Location = m[1]
				}
			} else {
				site.Fallback = true
				site.Messages = b.rawNonFrm
				for _, line := range b.rawNonFrm {
					if m := fileLineRe.FindStringSubmatch(line); len(m) == 2 {
						site.Location = m[1]
						break
					}
				}
			}
			sum.FailedTests[key] = site
		}
	}
	return sum, nil
}

func ParseBytes(b []byte) (*RunSummary, error) {
	return ParseStream(bytes.NewReader(b))
}
