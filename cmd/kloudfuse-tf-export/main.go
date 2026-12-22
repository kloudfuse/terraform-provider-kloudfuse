// Command kloudfuse-tf-export writes Terraform configuration for the objects
// that already exist on a Kloudfuse install, so they can be managed with the
// kloudfuse/kloudfuse provider. See internal/export.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/export"
)

// version is set by the release build; it's also the provider version written
// into provider.tf.
var version = "dev"

// snapshot is "true" in a snapshot build, which no release has the version
// of; the release build sets it.
var snapshot = "false"

const usage = `Usage: kloudfuse-tf-export --output-dir DIR [options]

Writes Terraform configuration for the objects that already exist on a
Kloudfuse install: an import block for each, the resource blocks Terraform
generates for them, and REPORT.md. It then checks that the configuration plans
nothing but the imports.

The install is read from KLOUDFUSE_URL and KLOUDFUSE_TOKEN (and
KLOUDFUSE_INSECURE_SKIP_VERIFY), as for the provider. Terraform %s or later
must be installed.

Supported resource types: %s

Options:
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kloudfuse-tf-export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, usage, "1.5", strings.Join(export.SupportedTypes(), ", "))
		fs.PrintDefaults()
	}
	var (
		outDir     = fs.String("output-dir", "", "directory to write into (required)")
		clobber    = fs.Bool("clobber", false, "empty the output directory first if it isn't empty")
		include    = fs.String("include", "", "comma-separated type.name patterns to export, such as 'kloudfuse_dashboard.*' (default: everything)")
		exclude    = fs.String("exclude", "", "comma-separated type.name patterns to leave out")
		idsFile    = fs.String("ids-file", "", `file of "<resource type> <import ID>" lines: export exactly these objects`)
		folder     = fs.String("folder", "", "comma-separated folder uids or title paths (Team/On-call): export only these folders, their subfolders and the objects in them")
		terraform  = fs.String("terraform", "terraform", "path to the terraform binary")
		skipVerify = fs.Bool("skip-verify", false, "skip the final terraform plan check")
		showVer    = fs.Bool("version", false, "print the version and exit")
	)
	fs.StringVar(outDir, "o", "", "shorthand for --output-dir")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVer {
		_, _ = fmt.Fprintln(stdout, "kloudfuse-tf-export", version)
		return 0
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 2
	}
	if *outDir == "" {
		_, _ = fmt.Fprintln(stderr, "--output-dir is required")
		fs.Usage()
		return 2
	}

	url := strings.TrimSpace(os.Getenv("KLOUDFUSE_URL"))
	// The same normalization as the provider's, so a token that works for
	// Terraform works here.
	token, err := client.NormalizeToken(os.Getenv("KLOUDFUSE_TOKEN"))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "KLOUDFUSE_TOKEN:", err)
		return 2
	}
	if url == "" || token == "" {
		_, _ = fmt.Fprintln(stderr, "set KLOUDFUSE_URL and KLOUDFUSE_TOKEN to the install's URL and an admin token")
		return 2
	}
	insecure := false
	if v := os.Getenv("KLOUDFUSE_INSECURE_SKIP_VERIFY"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "KLOUDFUSE_INSECURE_SKIP_VERIFY: %v\n", err)
			return 2
		}
		insecure = b
	}
	c, err := client.New(client.Config{URL: url, Token: token, InsecureSkipVerify: insecure,
		UserAgent: "kloudfuse-tf-export/" + version})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}

	filter := export.Filter{Include: splitList(*include), Exclude: splitList(*exclude), Folders: splitList(*folder)}
	if *idsFile != "" {
		f, err := os.Open(*idsFile)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		filter.IDs, err = export.ParseIDs(f)
		_ = f.Close()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", *idsFile, err)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := export.Run(ctx, export.Config{
		Client:     c,
		URL:        url,
		OutputDir:  *outDir,
		Clobber:    *clobber,
		Filter:     filter,
		Terraform:  *terraform,
		SkipVerify: *skipVerify,
		Version:    version,
		Unreleased: snapshot == "true",
		Log:        stderr,
	})
	switch {
	case res != nil && res.Report != "":
		total := 0
		for _, n := range res.Exported {
			total += n
		}
		_, _ = fmt.Fprintf(stderr, "Exported %d objects to %s; %d entries in %s need a look.\n", total, *outDir, len(res.Problems), res.Report)
		mustFix := 0
		for _, p := range res.Problems {
			if p.Kind == export.MustFix {
				mustFix++
			}
		}
		if mustFix > 0 {
			_, _ = fmt.Fprintf(stderr, "Warning: %d objects are under \"Must fix before applying\" in %s. Applying the configuration as generated would change them.\n", mustFix, res.Report)
		}
	case res != nil && res.Touched:
		// The directory was prepared, but REPORT.md couldn't be written.
		_, _ = fmt.Fprintf(stderr, "No report was written; %s may hold a partial export.\n", *outDir)
	case res != nil:
		// The problems were logged above; the output directory wasn't touched.
		_, _ = fmt.Fprintf(stderr, "Nothing was exported, and %s was left as it was.\n", *outDir)
	}
	if err != nil {
		if res != nil && res.Report != "" {
			_, _ = fmt.Fprintf(stderr, "Error: %v; see %s\n", err, res.Report)
		} else {
			_, _ = fmt.Fprintln(stderr, "Error:", err)
		}
		return 1
	}
	return 0
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
