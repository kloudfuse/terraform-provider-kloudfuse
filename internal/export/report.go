package export

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// writeReport writes REPORT.md: what was exported, what needs a human
// before applying, and what wasn't exported and why.
func writeReport(cfg Config, res *Result) error {
	var b strings.Builder
	version := cfg.Version
	if version == "" {
		version = "dev"
	}
	fmt.Fprintf(&b, "# kloudfuse-tf-export report\n\n")
	fmt.Fprintf(&b, "Exported from %s on %s by kloudfuse-tf-export %s.\n\n", redactURL(cfg.URL), cfg.now().UTC().Format("2006-01-02 15:04 MST"), version)

	if res.Failure != "" {
		b.WriteString("## The run failed\n\n")
		b.WriteString("The export stopped before it finished, so this configuration may be incomplete or not plan " +
			"cleanly: don't apply it. Fix the error and run the exporter again.\n\n")
		b.WriteString("```\n" + strings.TrimSpace(res.Failure) + "\n```\n\n")
	}
	b.WriteString("## Exported\n\n")
	if len(res.Exported) == 0 {
		b.WriteString("Nothing.\n\n")
	} else {
		b.WriteString("| Resource | Objects |\n| --- | --- |\n")
		for _, t := range sortedTypes(res.Exported) {
			fmt.Fprintf(&b, "| `%s` | %d |\n", t, res.Exported[t])
		}
		b.WriteString("\n")
	}

	sections := []struct {
		kind  ProblemKind
		title string
		lead  string
	}{
		{PlanChange, "Plan changes", "`terraform plan` on this configuration changes more than the imports. Fix these before applying."},
		{MustFix, "Must fix before applying", "Applying the configuration as generated would change these objects."},
		{NeedsAttention, "Needs attention before applying", ""},
		{NotExported, "Not exported", "These exist on the install but aren't in this configuration."},
	}
	for _, s := range sections {
		var rows []Problem
		for _, p := range res.Problems {
			if p.Kind == s.kind {
				rows = append(rows, p)
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&b, "## %s\n\n", s.title)
		if s.lead != "" {
			b.WriteString(s.lead + "\n\n")
		}
		b.WriteString("| Resource | Object | Detail |\n| --- | --- | --- |\n")
		for _, p := range rows {
			obj := p.Object
			if obj == "" {
				obj = "(all)"
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s |\n", p.Type, cell(obj), cell(p.Detail))
		}
		b.WriteString("\n")
	}

	if res.Failure != "" {
		b.WriteString("## Next steps\n\n")
		b.WriteString("Fix the error under \"The run failed\" and run the exporter again, with `--clobber` to replace this directory.\n")
		return finishReport(cfg, res, &b)
	}
	b.WriteString("## Next steps\n\n")
	b.WriteString("1. Fix every entry under \"Plan changes\" and \"Must fix before applying\", if there are any. Review the configuration, and move it into your own if you have one.\n")
	b.WriteString("2. Run `terraform plan`. It should list each object as imported and show no other changes, apart from `managed` turning `true` and the changes explained under \"Needs attention before applying\".\n")
	b.WriteString("3. Run `terraform apply`. It imports the objects and locks them: the Kloudfuse UI then refuses changes to them until they're detached from Terraform.\n\n")
	b.WriteString("Resource names come from titles, made unique in import ID order. A later export of a changed install can name objects differently, for example when a new dashboard has the same title as one exported before, so move its blocks into an existing configuration by import ID, not by name.\n")
	return finishReport(cfg, res, &b)
}

func finishReport(cfg Config, res *Result, b *strings.Builder) error {
	path := filepath.Join(cfg.OutputDir, reportFile)
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return err
	}
	res.Report = path
	return nil
}

// cell makes s safe for a Markdown table cell.
func cell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.Join(strings.Fields(s), " ")
}

// redactURL drops any user name and password from u, so they don't land in
// the report.
func redactURL(u string) string {
	parsed, err := url.Parse(u)
	if err != nil || parsed.User == nil {
		return u
	}
	parsed.User = nil
	return parsed.String()
}
