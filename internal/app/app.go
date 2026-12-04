package app

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/soulteary/pyreportcard-action/internal/checker"
	"github.com/soulteary/pyreportcard-action/internal/config"
	"github.com/soulteary/pyreportcard-action/internal/model"
	"github.com/soulteary/pyreportcard-action/internal/project"
	"github.com/soulteary/pyreportcard-action/internal/report"
)

func Run(args []string, out, errout io.Writer, version string) int {
	opts, e := parseOptions(args, errout)
	if e != nil {
		if e == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if opts.ver {
		fmt.Fprintln(out, version)
		return 0
	}
	fail := func(e error) int { fmt.Fprintln(errout, e); return 2 }
	if e = opts.validate(); e != nil {
		return fail(e)
	}
	abs, e := projectRoot(opts.root)
	if e != nil {
		return fail(e)
	}
	c, e := opts.loadConfig(abs)
	if e != nil {
		return fail(e)
	}
	files, e := project.Discover(abs, c.Exclude)
	if e != nil {
		return fail(e)
	}
	if len(files) == 0 {
		return fail(fmt.Errorf("no Python .py source files found"))
	}
	r, e := analyze(abs, c, files)
	if e != nil {
		return fail(e)
	}
	prior, e := baselineFingerprints(resolvePath(abs, opts.baseline), r)
	if e != nil {
		return fail(e)
	}
	report.Finalize(abs, &r, prior)
	outputDir := resolvePath(abs, opts.output)
	if e = report.Write(outputDir, r); e != nil {
		return fail(e)
	}
	if e = printResult(out, r, outputDir, opts.asJSON); e != nil {
		return fail(e)
	}
	return policyExit(r, opts.policy, opts.threshold)
}

type cliOptions struct {
	root          string
	cfg           string
	mode          string
	python        string
	projectPython string
	target        string
	output        string
	baseline      string
	policy        string
	threshold     float64
	asJSON        bool
	ver           bool
	positional    bool
}

func parseOptions(args []string, errout io.Writer) (cliOptions, error) {
	var opts cliOptions
	fs := flag.NewFlagSet("pyreportcard-cli", flag.ContinueOnError)
	fs.SetOutput(errout)
	fs.StringVar(&opts.root, "directory", ".", "project root")
	fs.StringVar(&opts.cfg, "config", "", "JSON config relative to project root")
	fs.StringVar(&opts.mode, "mode", "", "standard or typed (overrides config)")
	fs.StringVar(&opts.python, "python", "", "tool-environment Python executable")
	fs.StringVar(&opts.projectPython, "project-python", "", "Python with project dependencies for mypy")
	fs.StringVar(&opts.target, "target-version", "", "target Python version, e.g. py311")
	fs.StringVar(&opts.output, "output-dir", ".pyreportcard", "report directory relative to project root")
	fs.StringVar(&opts.baseline, "baseline", "", "previous complete compatible report.json")
	fs.StringVar(&opts.policy, "fail-on", "new-errors", "none, errors, new-errors, or findings")
	fs.Float64Var(&opts.threshold, "threshold", 0, "minimum score, 0 disables")
	fs.BoolVar(&opts.asJSON, "json", false, "emit JSON; exit policy still applies")
	fs.BoolVar(&opts.ver, "version", false, "print version")
	e := fs.Parse(args)
	opts.positional = fs.NArg() != 0
	return opts, e
}

func (opts cliOptions) validate() error {
	if opts.positional {
		return fmt.Errorf("unexpected positional arguments")
	}
	if math.IsNaN(opts.threshold) || math.IsInf(opts.threshold, 0) || opts.threshold < 0 || opts.threshold > 100 {
		return fmt.Errorf("threshold must be 0..100")
	}
	switch opts.policy {
	case "none", "errors", "new-errors", "findings":
	default:
		return fmt.Errorf("invalid fail-on policy")
	}
	return nil
}

func projectRoot(root string) (string, error) {
	abs, e := filepath.Abs(root)
	if e != nil {
		return "", e
	}
	return filepath.EvalSymlinks(abs)
}

func resolvePath(root, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

func (opts cliOptions) loadConfig(abs string) (config.Config, error) {
	c, e := config.Load(resolvePath(abs, opts.cfg))
	if e != nil {
		return config.Config{}, e
	}
	if opts.mode != "" {
		c.Mode = opts.mode
	}
	if opts.python != "" {
		c.Python = opts.python
	}
	if opts.projectPython != "" {
		c.ProjectPython = opts.projectPython
	}
	if opts.target != "" {
		c.TargetVersion = opts.target
	}
	if e := c.Validate(); e != nil {
		return config.Config{}, e
	}
	for _, p := range []*string{&c.Python, &c.ProjectPython} {
		if strings.ContainsAny(*p, "/\\") {
			*p = resolvePath(abs, *p)
		}
	}
	for _, p := range []*string{&c.RuffConfig, &c.BanditConfig, &c.MypyConfig} {
		*p = resolvePath(abs, *p)
	}
	return c, nil
}

func analyze(abs string, c config.Config, files []string) (model.Result, error) {
	r := model.Result{SchemaVersion: 1, ScoringVersion: 1, Mode: c.Mode, Files: len(files), Configuration: c, Checks: []model.Check{}}
	for _, tool := range []string{"ruff-lint", "ruff-format", "bandit", "radon"} {
		r.Checks = append(r.Checks, checker.Run(abs, files, c, tool))
	}
	if c.Mode == "typed" {
		r.Checks = append(r.Checks, checker.Run(abs, files, c, "mypy"))
	} else {
		r.Checks = append(r.Checks, model.Check{Tool: "mypy", Status: "skipped", Error: "enable typed profile to check types", Diagnostics: []model.Diagnostic{}})
	}
	profile, e := profileID(abs, c, r.Checks)
	if e != nil {
		return model.Result{}, e
	}
	r.Profile = profile
	return r, nil
}

func baselineFingerprints(path string, r model.Result) (map[string]int, error) {
	prior := map[string]int{}
	if path != "" {
		data, e := os.ReadFile(path)
		if e != nil {
			return nil, e
		}
		var old model.Result
		if e = json.Unmarshal(data, &old); e != nil {
			return nil, e
		}
		if old.SchemaVersion != 1 || old.ScoringVersion != 1 || old.Mode != r.Mode || old.Profile != r.Profile || !old.Complete {
			return nil, fmt.Errorf("baseline must be complete with matching profile, configuration, runtimes and tool versions")
		}
		for _, check := range old.Checks {
			for _, d := range check.Diagnostics {
				prior[d.Fingerprint]++
			}
		}
	}
	return prior, nil
}

func printResult(out io.Writer, r model.Result, outputDir string, asJSON bool) error {
	if asJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		if e := encoder.Encode(r); e != nil {
			return e
		}
	} else {
		fmt.Fprintf(out, "Python Report Card: %s (%s, %s)\nReports: %s\n", r.Grade, r.Mode, r.Status, outputDir)
	}
	return nil
}

func policyExit(r model.Result, policy string, threshold float64) int {
	if !r.Complete {
		return 2
	}
	violated := threshold > 0 && r.Score != nil && *r.Score < threshold
	for _, check := range r.Checks {
		for _, d := range check.Diagnostics {
			if policy == "findings" || policy == "errors" && d.Severity == "error" || policy == "new-errors" && d.Severity == "error" && d.New {
				violated = true
			}
		}
	}
	if violated {
		return 1
	}
	return 0
}

func profileID(root string, c config.Config, checks []model.Check) (string, error) {
	hash := sha256.New()
	paths := []string{}
	// Include native configuration (including nested Ruff configs); ignore only
	// directories excluded from the report's source manifest.
	e := filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		rel, _ := project.Relative(root, path)
		if rel != "." && project.Excluded(rel, c.Exclude) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		switch d.Name() {
		case "pyproject.toml", "ruff.toml", ".ruff.toml", "mypy.ini", ".mypy.ini", "setup.cfg", ".bandit":
			paths = append(paths, path)
		}
		return nil
	})
	if e != nil {
		return "", e
	}
	paths = append(paths, c.RuffConfig, c.BanditConfig, c.MypyConfig)
	sort.Strings(paths)
	for _, p := range paths {
		if p == "" {
			continue
		}
		data, e := os.ReadFile(p)
		if e != nil {
			return "", e
		}
		rel, e := project.Relative(root, p)
		if e != nil {
			rel = filepath.Base(p)
		}
		fmt.Fprintf(hash, "%s\x00%s\x00", rel, data)
	}
	c.Python = ""
	c.ProjectPython = ""
	c.RuffConfig = filepath.Base(c.RuffConfig)
	c.BanditConfig = filepath.Base(c.BanditConfig)
	c.MypyConfig = filepath.Base(c.MypyConfig)
	data, _ := json.Marshal(c)
	hash.Write(data)
	for _, check := range checks {
		fmt.Fprintf(hash, "%s\x00%s\x00%s\x00", check.Tool, check.Version, check.PythonVersion)
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}
