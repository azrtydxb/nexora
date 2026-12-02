package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// AuthResult is the part of `auth_answer_bench --json` the split-DNS gate reads: the median
// nanoseconds per hosted A query in each configuration.
type AuthResult struct {
	MedianNS struct {
		DefaultOnly float64 `json:"default_only"`
		Views2      float64 `json:"views_2"`
		Views32x128 float64 `json:"views_32x128"`
	} `json:"median_ns"`
}

// AuthConfig is one benchmark configuration's comparison across all rounds.
type AuthConfig struct {
	Name string
	// Gated configurations fail the gate when their median ratio exceeds the limit.
	Gated bool
	// BaseNS and HeadNS are the median-of-rounds times; Ratio is the median per-round head/base
	// ratio; Min and Max bound the per-round ratios (the noise the median hides).
	BaseNS, HeadNS, Ratio, Min, Max float64
}

// AuthVerdict is the outcome of comparing interleaved base and head rounds.
type AuthVerdict struct {
	Rounds  int
	Configs []AuthConfig
	Pass    bool
	Reasons []string
}

func (r AuthResult) values() [3]float64 {
	return [3]float64{r.MedianNS.DefaultOnly, r.MedianNS.Views2, r.MedianNS.Views32x128}
}

var authNames = [3]string{"default_only", "views_2", "views_32x128"}

// CompareAuth pairs base[i] with head[i], two benchmark runs made back to back in one round, and
// takes the median per-round head/base ratio of each configuration. Only default_only is gated:
// it fails when that ratio exceeds 1+maxRegress. The views_2 and views_32x128 ratios are reported.
func CompareAuth(base, head []AuthResult, maxRegress float64) (AuthVerdict, error) {
	if len(base) == 0 {
		return AuthVerdict{}, errors.New("no base rounds")
	}
	if len(base) != len(head) {
		return AuthVerdict{}, fmt.Errorf("%d base rounds but %d head rounds", len(base), len(head))
	}
	v := AuthVerdict{Rounds: len(base)}
	for c, name := range authNames {
		ratios := make([]float64, len(base))
		bs, hs := make([]float64, len(base)), make([]float64, len(base))
		for i := range base {
			b, h := base[i].values()[c], head[i].values()[c]
			if b <= 0 || h <= 0 {
				return AuthVerdict{}, fmt.Errorf("round %d has no %s time", i+1, name)
			}
			ratios[i], bs[i], hs[i] = h/b, b, h
		}
		sorted := append([]float64(nil), ratios...)
		sort.Float64s(sorted)
		v.Configs = append(v.Configs, AuthConfig{
			Name: name, Gated: c == 0,
			BaseNS: median(bs), HeadNS: median(hs), Ratio: median(ratios),
			Min: sorted[0], Max: sorted[len(sorted)-1],
		})
	}
	// The epsilon keeps a regression of exactly maxRegress passing despite float rounding.
	if g := v.Configs[0]; g.Ratio > 1+maxRegress+1e-9 {
		v.Reasons = append(v.Reasons, fmt.Sprintf("default_only %.2f%% slower (median of %d rounds)", (g.Ratio-1)*100, v.Rounds))
	}
	v.Pass = len(v.Reasons) == 0
	return v, nil
}

// Markdown renders the verdict as a job-summary table. In calibration (A/A) mode both sides are
// the same binary, so the ratios are pure noise and nothing is gated.
func (v AuthVerdict) Markdown(maxRegress float64, calibration bool) string {
	var b strings.Builder
	if calibration {
		fmt.Fprintf(&b, "### split-DNS answer path: A/A calibration (%d rounds)\n\nBoth sides are the same binary; the ratios are the measurement noise.\n\n", v.Rounds)
	} else {
		fmt.Fprintf(&b, "### split-DNS answer path: base vs head (%d rounds)\n\n", v.Rounds)
	}
	b.WriteString("| configuration | base ns/query | head ns/query | median ratio | min | max | gate |\n|---|---|---|---|---|---|---|\n")
	for _, c := range v.Configs {
		gate := "reported"
		if c.Gated && !calibration {
			gate = fmt.Sprintf("<= %.2f (%s)", 1+maxRegress, passFail(c.Ratio <= 1+maxRegress+1e-9))
		}
		fmt.Fprintf(&b, "| %s | %.2f | %.2f | %.4f | %.4f | %.4f | %s |\n", c.Name, c.BaseNS, c.HeadNS, c.Ratio, c.Min, c.Max, gate)
	}
	if calibration {
		fmt.Fprintf(&b, "\nNoise on the gated configuration: median %+.2f%%, worst round %+.2f%% (limit %.0f%%).\n",
			(v.Configs[0].Ratio-1)*100, (v.Configs[0].Max-1)*100, maxRegress*100)
	} else {
		fmt.Fprintf(&b, "\nGate (default_only, limit +%.0f%%): %s\n", maxRegress*100, passFail(v.Pass))
		for _, r := range v.Reasons {
			fmt.Fprintf(&b, "- %s\n", r)
		}
	}
	return b.String()
}

// runAuthBench runs one auth_answer_bench binary and parses the JSON report it prints on stdout.
func runAuthBench(ctx context.Context, bin string, rounds, queries int) (AuthResult, error) {
	//nolint:gosec // the benchmark binary paths are the operator's own flags
	cmd := exec.CommandContext(ctx, bin, "--rounds", fmt.Sprint(rounds), "--queries", fmt.Sprint(queries)) // nosemgrep: dangerous-exec-command
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return AuthResult{}, fmt.Errorf("%s: %w", bin, err)
	}
	var r AuthResult
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		return AuthResult{}, fmt.Errorf("%s output: %w", bin, err)
	}
	return r, nil
}

func cmdAuthGate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("auth-gate", flag.ContinueOnError)
	base := fs.String("base", "", "auth_answer_bench built from the merge base")
	head := fs.String("head", "", "auth_answer_bench built from the candidate")
	rounds := fs.Int("rounds", 9, "interleaved base/head rounds")
	benchRounds := fs.Int("bench-rounds", 15, "--rounds passed to each benchmark run")
	queries := fs.Int("queries", 1<<19, "--queries passed to each benchmark run")
	maxRegress := fs.Float64("max-regress", 0.05, "largest tolerated default_only increase (fraction)")
	aa := fs.Bool("aa", false, "A/A calibration: run base against itself, report noise, gate nothing")
	summary := fs.String("summary", "", "append the markdown summary to this file (GITHUB_STEP_SUMMARY)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *base == "" || (*head == "" && !*aa) {
		return errors.New("--base and --head are required (--head is ignored with --aa)")
	}
	if *rounds < 1 || *maxRegress < 0 || *maxRegress >= 1 {
		return errors.New("--rounds must be >= 1 and --max-regress in [0, 1)")
	}
	candidate := *head
	if *aa {
		candidate = *base
	}
	var bs, hs []AuthResult
	for i := 1; i <= *rounds; i++ {
		// Alternate which side runs first so slow drift does not favour either.
		order := [2]*[]AuthResult{&bs, &hs}
		bins := [2]string{*base, candidate}
		if i%2 == 0 {
			order[0], order[1], bins[0], bins[1] = order[1], order[0], bins[1], bins[0]
		}
		for k := range order {
			r, err := runAuthBench(ctx, bins[k], *benchRounds, *queries)
			if err != nil {
				return err
			}
			*order[k] = append(*order[k], r)
		}
	}
	v, err := CompareAuth(bs, hs, *maxRegress)
	if err != nil {
		return err
	}
	md := v.Markdown(*maxRegress, *aa)
	fmt.Print(md)
	if *summary != "" {
		f, err := os.OpenFile(*summary, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, werr := f.WriteString(md + "\n")
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return werr
		}
	}
	if !*aa && !v.Pass {
		return errGateFailed
	}
	return nil
}
