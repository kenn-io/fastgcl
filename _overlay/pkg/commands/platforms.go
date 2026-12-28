package commands

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/golangci/golangci-lint/v2/pkg/exitcodes"
	"github.com/golangci/golangci-lint/v2/pkg/goanalysis"
	"github.com/golangci/golangci-lint/v2/pkg/lint"
	"github.com/golangci/golangci-lint/v2/pkg/printers"
)

// newPlatformsCommand lints the module for several operating systems at once.
//
// The first one is linted completely. For each other one, only packages that
// differ from the first are linted: their files, or something that they use from
// another package. All other packages are type checked, so code that does not build
// on that system fails the run.
func newPlatformsCommand() *cobra.Command {
	var goos []string
	cmd := &cobra.Command{
		Use:   "platforms --goos linux,windows,darwin -- [run flags] [packages]",
		Short: "Lint the code for several operating systems at once.",
		Long: "Lint the code for several operating systems at once.\n\n" +
			"The first system is linted completely. On the others, a package is only type\n" +
			"checked if its files are the same as on the first, and what it uses from other\n" +
			"packages too. That misses a finding that differs because the standard library or\n" +
			"a downloaded module does. To cover those too, run the linter once for each\n" +
			"system with GOOS set.\n\n" +
			"Each system writes its own report files: report.json becomes report.linux.json.",
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, args []string) error {
			return runPlatforms(goos, args)
		},
	}
	cmd.Flags().StringSliceVar(&goos, "goos", []string{runtime.GOOS}, "Operating systems, the base system first")
	return cmd
}

func runPlatforms(goos, args []string) error {
	if len(goos) == 0 {
		return errors.New("no operating system given")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}

	// Each system gets its own profile beside its statistics.
	stats := os.Getenv(goanalysis.EnvStats)
	if stats != "" {
		if err := os.MkdirAll(stats, 0o755); err != nil {
			return err
		}
	}

	// The base system tells the others what its results depend on.
	dir, err := os.MkdirTemp("", "fastgcl-platforms-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	observed := filepath.Join(dir, "observed")
	if err := os.WriteFile(observed, nil, 0o600); err != nil {
		return err
	}

	type outcome struct {
		out  bytes.Buffer
		err  error
		took time.Duration
	}
	results := make([]outcome, len(goos))
	var wg sync.WaitGroup
	for i, name := range goos {
		wg.Go(func() {
			start := time.Now()
			run := []string{"run", "--allow-parallel-runners"}
			if stats != "" {
				run = append(run, "--cpu-profile-path", filepath.Join(stats, name+".pprof"))
			}
			cmd := exec.Command(self, slices.Concat(run, args)...)
			cmd.Env = append(os.Environ(), "GOOS="+name, lint.EnvProcs+"="+strconv.Itoa(len(goos)), printers.EnvReportSystem+"="+name)
			if i > 0 {
				cmd.Env = append(cmd.Env, lint.EnvBaseGOOS+"="+goos[0], goanalysis.EnvObservedOut+"=", goanalysis.EnvObservedIn+"="+observed)
			} else {
				cmd.Env = append(cmd.Env, lint.EnvBaseGOOS+"=", goanalysis.EnvObservedOut+"="+observed, goanalysis.EnvObservedIn+"=")
				defer func() { _ = os.WriteFile(observed+goanalysis.ObservedEnd, nil, 0o600) }()
			}
			cmd.Stdout = &results[i].out
			cmd.Stderr = &results[i].out
			results[i].err = cmd.Run()
			results[i].took = time.Since(start)
		})
	}
	wg.Wait()

	code := exitcodes.Success
	for i, name := range goos {
		r := &results[i]
		fmt.Fprintf(os.Stdout, "%s (%.1fs):\n%s", name, r.took.Seconds(), r.out.String())
		if out := r.out.String(); out != "" && !strings.HasSuffix(out, "\n") {
			fmt.Fprintln(os.Stdout)
		}
		if r.err == nil {
			continue
		}
		exit, ok := errors.AsType[*exec.ExitError](r.err)
		if !ok {
			return fmt.Errorf("lint for %s: %w", name, r.err)
		}
		if exit.ExitCode() < 0 {
			code = exitcodes.Failure
		}
		code = max(code, exit.ExitCode())
	}
	if code != exitcodes.Success {
		_ = os.RemoveAll(dir) // Exit skips deferred calls
		os.Exit(code)
	}
	return nil
}
