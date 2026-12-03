package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	ds "github.com/somak2kai/beats/pkg/types"
	"github.com/somak2kai/beats/pkg/util"
)

const (
	prBranch     = "beats-pr"
	targetBranch = "beats-target"
)

type prFinding struct {
	File string
	Func string
	Main *ds.ScanFunc // nil when the function is not in the main branch scan
	Pr   *ds.ScanFunc
}

const (
	statusNewOutlier   = "new outlier"
	statusStillOutlier = "still an outlier"
	statusFixed        = "outlier fixed"       // now joins a cluster
	statusDrifted      = "outlier drifted"     // still an orphan, no longer near any cluster
	statusUnclustered  = "outlier unclustered" // no longer clustered at all (e.g. too small), cannot judge
	statusOK           = "ok"
)

// reviewPr scans the pr branch and the branch it targets, and compares every
// function the pr touches between the two.
func reviewPr(prURL string) error {
	owner, name, number, err := parsePrURL(prURL)
	if err != nil {
		return err
	}

	// 1. ask github for the pr; a failure means it does not exist or is not public.
	repoName := owner + "/" + name
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/pulls/%d", repoName, number)
	body, err := githubGet(apiURL, "application/vnd.github+json")
	if err != nil {
		return err
	}
	var pr struct {
		Head struct{ Ref string } `json:"head"`
		Base struct{ Ref string } `json:"base"` // the branch the pr targets: usually the "main" side
	}
	if err := json.Unmarshal(body, &pr); err != nil {
		return fmt.Errorf("decode pr: %w", err)
	}
	slog.Info("pull request found", slog.String("repository", repoName), slog.Int("number", number),
		slog.String("branch", pr.Head.Ref), slog.String("base", pr.Base.Ref))

	// 2. the whole pr diff in one request; keep only .go and .java changes.
	diff, err := githubGet(apiURL, "application/vnd.github.diff")
	if err != nil {
		return err
	}
	lines := diffLines(string(diff))
	if len(lines) == 0 {
		slog.Info("pr does not change any .go or .java files, nothing to analyze")
		return nil
	}
	slog.Info("pr changes source files", slog.Int("files", len(lines)))

	// 3. scan the pr branch and the branch it targets, both from the pr's repository.
	dir, err := os.MkdirTemp("", "beats-pr-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir) //nolint:errcheck
	slog.Info("fetching pr and target branch", slog.String("dir", dir))
	if err := fetchPr(dir, "https://github.com/"+repoName+".git", number, pr.Base.Ref); err != nil {
		return err
	}

	slog.Info("scanning pr branch now", slog.String("branch", pr.Head.Ref))
	prState, err := scanBranch(dir, prBranch)
	if err != nil {
		return err
	}
	slog.Info("scanning pr branch end", slog.String("branch", pr.Head.Ref))

	slog.Info("scanning target branch now", slog.String("branch", pr.Base.Ref))
	targetState, err := scanBranch(dir, targetBranch)
	if err != nil {
		return err
	}
	slog.Info("scanning target branch end", slog.String("branch", pr.Base.Ref))

	// 4. find the changed functions and their outlier status on both branches.
	findings := changedFuncs(lines, prState, targetState)
	for _, f := range findings {
		slog.Info("function changed in pr", slog.String("file", f.File), slog.String("func", f.Func), slog.Bool("in_target_scan", f.Main != nil))
	}

	// 5. report.
	printPrReport(repoName, number, pr.Base.Ref, findings)
	return nil
}

// parsePrURL splits https://github.com/<owner>/<repo>/pull/<number>.
func parsePrURL(raw string) (owner, name string, number int, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", 0, fmt.Errorf("invalid pr url %q: %w", raw, err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if u.Host != "github.com" || len(parts) < 4 || parts[2] != "pull" {
		return "", "", 0, fmt.Errorf("invalid pr url %q, expected https://github.com/<owner>/<repo>/pull/<number>", raw)
	}
	number, err = strconv.Atoi(parts[3])
	if err != nil {
		return "", "", 0, fmt.Errorf("invalid pr number in %q", raw)
	}
	return parts[0], parts[1], number, nil
}

// githubGet calls the github api and returns the response body. accept picks
// the format: json, or a unified diff.
//
// TODO: requests are unauthenticated since beats only supports public (oss)
// repositories. Add token auth to support private repositories and to lift
// github's unauthenticated rate limit (60 requests per hour per ip). The git
// fetch in checkoutPr would need the same token for private repositories.
func githubGet(apiURL, accept string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	// optional: an authenticated request gets a much higher github rate limit use if set up.
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github request %s: %w", apiURL, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("github: %s not found (only public repositories are supported)", apiURL)
	case resp.StatusCode != http.StatusOK:
		// e.g. 406 when the diff is too large for github to render.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("github: %s returned %s: %s", apiURL, resp.Status, strings.TrimSpace(string(body)))
	}
	return io.ReadAll(resp.Body)
}

// diffLines returns, per .go/.java file, the lines the pr changed in its version
// of the file. A deletion marks the line where it was, so a function that only
// lost lines still counts as changed. Deleted files are skipped.
func diffLines(diff string) map[string]map[int]bool {
	out := map[string]map[int]bool{}
	var cur map[int]bool // nil: current file is not analyzed
	header, n := false, 0
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			header, cur = true, nil
		case strings.HasPrefix(l, "@@"):
			// @@ -oldStart[,count] +newStart[,count] @@
			header = false
			if f := strings.Fields(l); len(f) >= 3 {
				n = hunkStart(f[2])
			}
		case header:
			// "+++ b/<path>" names the file; "+++ /dev/null" (deleted) never matches.
			if f, ok := strings.CutPrefix(l, "+++ b/"); ok && util.IsAcceptedLanguageFile(f) {
				cur = map[int]bool{}
				out[f] = cur
			}
		case cur == nil:
		case strings.HasPrefix(l, "+"):
			cur[n] = true
			n++
		case strings.HasPrefix(l, "-"):
			cur[n] = true
		case strings.HasPrefix(l, `\`): // "\ No newline at end of file"
		default:
			n++
		}
	}
	return out
}

// hunkStart turns "-12,7" or "+12" into 12.
func hunkStart(field string) int {
	start, _, _ := strings.Cut(field[1:], ",")
	n, _ := strconv.Atoi(start)
	return n
}

// fetchPr shallow-fetches the pr head and the branch it targets into dir in one
// fetch, so the files both sides share are downloaded once. pull/<n>/head is
// fetched from the base repository, which also works for prs opened from forks.
func fetchPr(dir, cloneURL string, number int, target string) error {
	if err := git(dir, "init", "-q"); err != nil {
		return err
	}
	return git(dir, "fetch", "-q", "--depth", "1", cloneURL,
		fmt.Sprintf("pull/%d/head:%s", number, prBranch),
		fmt.Sprintf("%s:%s", target, targetBranch))
}

func git(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// scanBranch checks out branch and scans it (dry run: nothing is persisted).
func scanBranch(dir, branch string) (*State, error) {
	if err := git(dir, "checkout", "-q", branch); err != nil {
		return nil, err
	}
	s, err := (&Beats{IsDryRun: true}).scan(dir)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", branch, err)
	}
	return s, nil
}

// funcKey identifies a function on either branch: its repo relative file (as
// github reports it) and its name.
type funcKey struct{ File, Func string }

func keyOf(s *State, m *ds.FunctionMeta) funcKey {
	// scanned paths are the checkout dir plus the repo relative path.
	rel, err := filepath.Rel(s.RepositoryPath, m.FileMeta.Path)
	if err != nil {
		rel = m.FileMeta.Path
	}
	return funcKey{File: filepath.ToSlash(rel), Func: funcName(m)}
}

// changedFuncs finds the functions the pr changed (on the pr branch, the ones
// that overlap a changed line) and looks all of them up on both branches.
func changedFuncs(lines map[string]map[int]bool, prState, targetState *State) []*prFinding {
	// 1. one pass over the pr branch: the functions f1..fn the pr changed.
	changed := map[funcKey]bool{}
	for _, m := range slices.Concat(prState.FunctionMetadata, prState.Java.FunctionMetadata) {
		k := keyOf(prState, m)
		if changedLines, ok := lines[k.File]; ok && overlaps(m, changedLines) {
			changed[k] = true
		}
	}

	// 2. how each of them clustered on both branches.
	prFuncs := lookupAll(prState, changed)
	targetFuncs := lookupAll(targetState, changed)

	var findings []*prFinding
	for k := range changed {
		findings = append(findings, &prFinding{
			File: k.File,
			Func: k.Func,
			Pr:   prFuncs[k],
			Main: targetFuncs[k], // nil when the target branch does not have the function
		})
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		return findings[i].Func < findings[j].Func
	})
	return findings
}

// lookupAll finds the wanted functions in a scan, walking each list of the scan
// once, and records how each clustered: the cluster it joined, or whether it is
// an orphan, and an outlier when the orphan has a candidate cluster (the rule
// beats query outlier uses). A function the branch does not have is left out.
func lookupAll(s *State, wanted map[funcKey]bool) map[funcKey]*ds.ScanFunc {
	found := map[funcKey]*ds.ScanFunc{}
	for _, m := range slices.Concat(s.FunctionMetadata, s.Java.FunctionMetadata) {
		if k := keyOf(s, m); wanted[k] && found[k] == nil {
			found[k] = &ds.ScanFunc{Meta: *m}
		}
	}

	for _, c := range slices.Concat(s.IdentifiedCluster, s.Java.IdentifiedCluster) {
		for i := range c.Members {
			if f := found[keyOf(s, &c.Members[i])]; f != nil {
				f.Cluster = c.ShapeHash
			}
		}
	}
	for _, m := range slices.Concat(s.OrphanMetas, s.Java.OrphanMetas) {
		if f := found[keyOf(s, m)]; f != nil {
			f.Orphan = true
		}
	}
	for _, o := range slices.Concat(s.OrphanedFunctions, s.Java.OrphanedFunctions) {
		// a name can appear twice in a file (e.g. java overloads); any outlier copy wins.
		if f := found[keyOf(s, &o.Meta)]; f != nil && len(o.Candidates) > 0 {
			f.Orphan = true
			f.Closest = &o.Candidates[0]
		}
	}
	return found
}

func funcName(m *ds.FunctionMeta) string {
	if m.Receiver != "" {
		return m.Receiver + "." + m.Name
	}
	return m.Name
}

func overlaps(m *ds.FunctionMeta, lines map[int]bool) bool {
	for l := m.Start_line; l <= m.End_line; l++ {
		if lines[l] {
			return true
		}
	}
	return false
}

func printPrReport(repo string, number int, target string, findings []*prFinding) {
	fmt.Printf("beats pr report: %s#%d\n", repo, number)
	fmt.Printf("changed functions: %d\n\n", len(findings))

	groups := map[string][]*prFinding{}
	for _, f := range findings {
		if s := f.status(); s != statusOK {
			groups[s] = append(groups[s], f)
		}
	}

	if len(groups) == 0 {
		fmt.Println("green: no changed function is an outlier")
		return
	}
	printFindings(fmt.Sprintf("new outliers (not an outlier on %s, is one in this pr)", target), groups[statusNewOutlier])
	printFindings(fmt.Sprintf("still outliers (outlier on %s and in this pr)", target), groups[statusStillOutlier])
	printFindings(fmt.Sprintf("fixed (outlier on %s, joins a cluster in this pr)", target), groups[statusFixed])
	printFindings(fmt.Sprintf("still an outlier, drifted further (reported as an outlier on %s; this pr does not resolve it)", target), groups[statusDrifted])
	printFindings(fmt.Sprintf("unclustered (outlier on %s, in this pr not clustered at all, e.g. too small)", target), groups[statusUnclustered])
}

func printFindings(title string, findings []*prFinding) {
	if len(findings) == 0 {
		return
	}
	fmt.Printf("%s: %d\n", title, len(findings))
	for _, f := range findings {
		loc := fmt.Sprintf("  %s:%d  %s", f.File, f.Pr.Meta.Start_line, f.Func)
		switch {
		case f.Pr.IsOutlier():
			fmt.Printf("%s  closest cluster=%s score=%.3f\n", loc, f.Pr.Closest.ShapeHash, f.Pr.Closest.ArithScore)
		case f.Pr.Cluster != "":
			fmt.Printf("%s  joins cluster=%s\n", loc, f.Pr.Cluster)
		default:
			fmt.Printf("%s  was near cluster=%s\n", loc, f.Main.Closest.ShapeHash)
		}
	}
	fmt.Println()
}

func (f prFinding) status() string {
	wasOutlier := f.Main != nil && f.Main.IsOutlier()
	switch {
	case f.Pr.IsOutlier() && wasOutlier:
		return statusStillOutlier
	case f.Pr.IsOutlier():
		return statusNewOutlier
	case !wasOutlier:
		return statusOK
	case f.Pr.Cluster != "":
		return statusFixed
	case f.Pr.Orphan:
		return statusDrifted
	default:
		return statusUnclustered
	}
}
