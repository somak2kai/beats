package main

import (
	"testing"

	ds "github.com/somak2kai/beats/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePrURL(t *testing.T) {
	owner, name, number, err := parsePrURL("https://github.com/somak2kai/beats/pull/42")
	require.NoError(t, err)
	assert.Equal(t, "somak2kai", owner)
	assert.Equal(t, "beats", name)
	assert.Equal(t, 42, number)

	// trailing segments such as /files are fine.
	_, _, number, err = parsePrURL("https://github.com/somak2kai/beats/pull/7/files")
	require.NoError(t, err)
	assert.Equal(t, 7, number)

	for _, bad := range []string{
		"https://gitlab.com/a/b/pull/1",
		"https://github.com/a/b/issues/1",
		"https://github.com/a/b/pull/abc",
		"https://github.com/a/b",
	} {
		_, _, _, err := parsePrURL(bad)
		assert.Error(t, err, bad)
	}
}

func TestDiffLines(t *testing.T) {
	diff := "diff --git a/pkg/a.go b/pkg/a.go\n" +
		"index 1..2 100644\n" +
		"--- a/pkg/a.go\n" +
		"+++ b/pkg/a.go\n" +
		"@@ -10,4 +10,4 @@ func a() {\n" +
		" ctx\n" + // new 10
		"-removed\n" + // marks new 11
		"+added\n" + // new 11
		" ctx\n" + // new 12
		"@@ -30 +30,2 @@\n" +
		" ctx\n" + // new 30
		"+tail\n" + // new 31
		`\ No newline at end of file` + "\n" +
		"diff --git a/README.md b/README.md\n" +
		"--- a/README.md\n" +
		"+++ b/README.md\n" +
		"@@ -1 +1 @@\n" +
		"-x\n" +
		"+y\n" +
		"diff --git a/pkg/gone.go b/pkg/gone.go\n" +
		"deleted file mode 100644\n" +
		"--- a/pkg/gone.go\n" +
		"+++ /dev/null\n" +
		"@@ -1,2 +0,0 @@\n" +
		"-package pkg\n" +
		"-func Gone() {}\n"
	assert.Equal(t, map[string]map[int]bool{"pkg/a.go": {11: true, 31: true}}, diffLines(diff))
}

func TestPrFindingStatus(t *testing.T) {
	plain := &ds.ScanFunc{}
	clustered := &ds.ScanFunc{Cluster: "c1"}
	orphan := &ds.ScanFunc{Orphan: true}
	outlier := &ds.ScanFunc{Orphan: true, Closest: &ds.ClusterCandidate{ShapeHash: "abc"}}

	cases := []struct {
		name string
		main *ds.ScanFunc
		pr   *ds.ScanFunc
		want string
	}{
		{"outlier joins a cluster", outlier, clustered, statusFixed},
		{"outlier drifts away from every cluster", outlier, orphan, statusDrifted},
		{"outlier no longer clustered", outlier, plain, statusUnclustered},
		{"outlier kept", outlier, outlier, statusStillOutlier},
		{"became outlier", plain, outlier, statusNewOutlier},
		{"new function is outlier", nil, outlier, statusNewOutlier},
		{"nothing to report", plain, plain, statusOK},
		{"new plain function", nil, plain, statusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, prFinding{Main: c.main, Pr: c.pr}.status())
		})
	}
}

func TestChangedFuncs(t *testing.T) {
	fn := func(name string, start, end int) ds.FunctionMeta {
		return ds.FunctionMeta{Name: name, FileMeta: ds.FileMeta{Path: "/tmp/beats-pr-1/pkg/a.go"}, Start_line: start, End_line: end}
	}
	outlier := func(m ds.FunctionMeta) *ds.OrphanedFunction {
		return &ds.OrphanedFunction{Meta: m, Candidates: []ds.ClusterCandidate{{ShapeHash: "abc"}}}
	}

	// target branch: Fix and Untouched are outliers.
	mainFix, mainUntouched := fn("Fix", 1, 10), fn("Untouched", 20, 30)
	target := &State{
		RepositoryPath:    "/tmp/beats-pr-1",
		Java:              &StateJava{},
		FunctionMetadata:  []*ds.FunctionMeta{&mainFix, &mainUntouched},
		OrphanedFunctions: []*ds.OrphanedFunction{outlier(mainFix), outlier(mainUntouched)},
	}

	// pr branch: Fix joins a cluster, Untouched stays an outlier, Brand is a new outlier.
	prFix, prUntouched, prBrand := fn("Fix", 1, 10), fn("Untouched", 20, 30), fn("Brand", 40, 50)
	pr := &State{
		RepositoryPath:    "/tmp/beats-pr-1",
		Java:              &StateJava{},
		FunctionMetadata:  []*ds.FunctionMeta{&prFix, &prUntouched, &prBrand},
		IdentifiedCluster: []*ds.Cluster{{ShapeHash: "c1", Members: []ds.FunctionMeta{prFix}}},
		OrphanedFunctions: []*ds.OrphanedFunction{outlier(prUntouched), outlier(prBrand)},
	}

	// the pr changes lines inside Fix and Brand, not Untouched.
	lines := map[string]map[int]bool{"pkg/a.go": {5: true, 45: true}}

	findings := changedFuncs(lines, pr, target)
	require.Len(t, findings, 2)
	assert.Equal(t, "Brand", findings[0].Func)
	assert.Nil(t, findings[0].Main, "Brand does not exist on the target branch")
	assert.Equal(t, statusNewOutlier, findings[0].status())
	assert.Equal(t, "Fix", findings[1].Func)
	assert.Equal(t, statusFixed, findings[1].status())
	assert.Equal(t, "c1", findings[1].Pr.Cluster)
}
