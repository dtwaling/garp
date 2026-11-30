package systems

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"garp/eval/internal/boundedrun"
)

// Terms removes whitelisted query flags and their values. Callers must first
// validate args with queryset.Validate; this is not a second syntax validator.
func Terms(args []string) []string {
	var terms []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--distance", "-m":
			i++
		default:
			if !strings.HasPrefix(args[i], "-") {
				terms = append(terms, args[i])
			}
		}
	}
	return terms
}

// RunRG intersects whole-word, case-insensitive term matches. It retains rg's
// default binary handling and reports every surviving file, in path order.
// rootAbs and the verified-cache/validated-args contract match RunGarp.
func RunRG(rn *boundedrun.Runner, label, rootAbs string, args []string) (Run, error) {
	if rn == nil {
		return Run{}, boundedrun.ErrUnavailable
	}
	bin, err := exec.LookPath("rg")
	if err != nil {
		return Run{}, err
	}
	start := time.Now()
	r := Run{}
	files := []string{rootAbs}
	terms := Terms(args)
	if len(terms) == 0 {
		files = nil
	}
	for _, term := range terms {
		var next []string
		for begin := 0; begin < len(files); begin += 500 {
			argv := []string{"--no-config", "-l", "-i", "-w", "--no-ignore", "--hidden", "--sort", "path"}
			if !strings.ContainsAny(term, "|*") {
				argv = append(argv, "-F", term)
			} else {
				literal := !strings.Contains(term, "*")
				if literal {
					argv = append(argv, "-F")
				}
				for _, alt := range strings.Split(term, "|") {
					pattern := alt
					if prefix, wild := strings.CutSuffix(alt, "*"); wild {
						pattern = `\b` + regexp.QuoteMeta(prefix) + `[A-Za-z0-9_.-]*`
					} else if !literal {
						pattern = regexp.QuoteMeta(alt)
					}
					argv = append(argv, "-e", pattern)
				}
			}
			argv = append(argv, "--")
			argv = append(argv, files[begin:min(begin+500, len(files))]...)
			res, err := rn.Run(context.Background(), boundedrun.Spec{Source: "rg", Label: label, Binary: bin, Args: argv})
			if err != nil {
				r.Wall = time.Since(start)
				return r, fmt.Errorf("rg: %w", err)
			}
			if res.Outcome != boundedrun.OutcomeExited || (res.ExitCode != 0 && res.ExitCode != 1) {
				r.Wall = time.Since(start)
				return r, fmt.Errorf("rg: exit status %d, signal: %s", res.ExitCode, res.Signal)
			}
			if len(res.Stdout) != 0 {
				next = append(next, strings.Split(strings.TrimSuffix(string(res.Stdout), "\n"), "\n")...)
			}
		}
		files = unique(next)
		sort.Strings(files)
	}
	for _, file := range files {
		r.Ranking = append(r.Ranking, strings.TrimPrefix(file, rootAbs+"/"))
	}
	r.Stdout = []byte(strings.Join(r.Ranking, "\n"))
	r.Wall = time.Since(start)
	return r, nil
}

// RGVersion records the installed baseline's version, not a harness pin.
func RGVersion(rn *boundedrun.Runner) (string, error) {
	if rn == nil {
		return "", boundedrun.ErrUnavailable
	}
	bin, err := exec.LookPath("rg")
	if err != nil {
		return "", err
	}
	res, err := rn.Run(context.Background(), boundedrun.Spec{Source: "rg", Label: "version", Binary: bin, Args: []string{"--version"}})
	if err != nil {
		return "", fmt.Errorf("rg version: %w", err)
	}
	if res.Outcome != boundedrun.OutcomeExited || res.ExitCode != 0 {
		return "", fmt.Errorf("rg version: exit status %d, signal: %s", res.ExitCode, res.Signal)
	}
	line, _, _ := strings.Cut(string(res.Stdout), "\n")
	return line, nil
}
