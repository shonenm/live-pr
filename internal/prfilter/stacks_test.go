package prfilter

import (
	"testing"

	gh "github.com/shonenm/live-pr/v2/internal/github"
)

func TestBuildPRStacksUsesExactBaseHeadGraph(t *testing.T) {
	prs := []gh.PR{
		{Number: 3, Title: "UI", BaseRefName: "stack/api", HeadRefName: "stack/ui"},
		{Number: 2, Title: "API", BaseRefName: "stack/model", HeadRefName: "stack/api"},
		{Number: 1, Title: "Model", BaseRefName: "main", HeadRefName: "stack/model"},
		{Number: 4, Title: "Independent", BaseRefName: "main", HeadRefName: "other"},
	}
	stacks := BuildStacks(prs)
	if len(stacks) != 2 || len(stacks[0].Entries) != 3 || len(stacks[1].Entries) != 1 {
		t.Fatalf("stacks = %#v", stacks)
	}
	for i, want := range []int{1, 2, 3} {
		if stacks[0].Entries[i].PR.Number != want || stacks[0].Entries[i].Depth != i {
			t.Fatalf("chain[%d] = %#v", i, stacks[0].Entries[i])
		}
	}
	if stacks[1].Entries[0].PR.Number != 4 {
		t.Fatalf("independent stack = %#v", stacks[1])
	}
}

func TestBuildPRStacksSupportsBranchesWithoutTitleHeuristics(t *testing.T) {
	prs := []gh.PR{
		{Number: 2, Title: "same", BaseRefName: "root", HeadRefName: "child-a"},
		{Number: 3, Title: "same", BaseRefName: "root", HeadRefName: "child-b"},
		{Number: 1, Title: "different", BaseRefName: "main", HeadRefName: "root"},
		{Number: 4, Title: "same", BaseRefName: "main", HeadRefName: "unrelated"},
	}
	stacks := BuildStacks(prs)
	if len(stacks) != 2 || len(stacks[0].Entries) != 3 || stacks[0].Entries[1].Depth != 1 || stacks[0].Entries[2].Depth != 1 || len(stacks[1].Entries) != 1 {
		t.Fatalf("branched stacks = %#v", stacks)
	}
}

func TestDuplicateHeadBranchesDoNotInventStackParent(t *testing.T) {
	prs := []gh.PR{{Number: 1, HeadRefName: "same"}, {Number: 2, HeadRefName: "same"}, {Number: 3, BaseRefName: "same", HeadRefName: "child"}}
	stacks := BuildStacks(prs)
	if len(stacks) != 3 {
		t.Fatalf("ambiguous head created stack: %#v", stacks)
	}
}

func TestBuildStacksConnectsSyntheticMergeBaseViaBaseRefParents(t *testing.T) {
	prs := []gh.PR{
		{
			Number:         1898,
			Title:          "feat: credential command",
			BaseRefName:    "1867-feat-credential-command-stack-base",
			BaseRefOID:     "23ec1994b",
			BaseRefParents: []string{"de7d68e1a", "cd5451179", "c7d340708"},
			HeadRefName:    "1867-feat-credential-command",
			HeadRefOID:     "67b8220d7",
		},
		{
			Number:      1989,
			Title:       "docs: credential command output",
			BaseRefName: "1898-docs-time-encodings",
			BaseRefOID:  "c7d340708",
			HeadRefName: "1898-docs-credential-command-output",
			HeadRefOID:  "cd5451179",
		},
		{
			Number:      1984,
			Title:       "docs: time encodings",
			BaseRefName: "main",
			BaseRefOID:  "main00001",
			HeadRefName: "1898-docs-time-encodings",
			HeadRefOID:  "c7d340708",
		},
	}
	stacks := BuildStacksWithOptions(prs, StackOptions{DefaultBranch: "main"})
	if len(stacks) != 1 || len(stacks[0].Entries) != 3 {
		t.Fatalf("stacks = %#v", stacks)
	}
	for i, want := range []int{1984, 1989, 1898} {
		if stacks[0].Entries[i].PR.Number != want || stacks[0].Entries[i].Depth != i {
			t.Fatalf("entry[%d] = %#v, want #%d depth %d", i, stacks[0].Entries[i], want, i)
		}
	}
	if unresolved := UnresolvedStackBases(prs, StackOptions{DefaultBranch: "main"}); len(unresolved) != 0 {
		t.Fatalf("unresolved = %v, want empty", unresolved)
	}
}

func TestBuildStacksPrefersMostSpecificAncestorWhenBothMatchBaseParents(t *testing.T) {
	// Even if #1984 appears earlier in BaseRefParents than #1989, #1984 is an
	// ancestor of #1989 so #1898 must attach under #1989.
	prs := []gh.PR{
		{
			Number:         1898,
			BaseRefName:    "synthetic-base",
			BaseRefOID:     "merge001",
			BaseRefParents: []string{"c7d340708", "cd5451179"},
			HeadRefName:    "feat",
			HeadRefOID:     "feat001",
		},
		{Number: 1989, BaseRefName: "spec-1", BaseRefOID: "c7d340708", HeadRefName: "spec-2", HeadRefOID: "cd5451179"},
		{Number: 1984, BaseRefName: "main", BaseRefOID: "main000", HeadRefName: "spec-1", HeadRefOID: "c7d340708"},
	}
	stacks := BuildStacksWithOptions(prs, StackOptions{DefaultBranch: "main"})
	if len(stacks) != 1 || len(stacks[0].Entries) != 3 {
		t.Fatalf("stacks = %#v", stacks)
	}
	if stacks[0].Entries[2].PR.Number != 1898 || stacks[0].Entries[2].Depth != 2 {
		t.Fatalf("child attached at wrong depth: %#v", stacks[0].Entries)
	}
}

func TestBuildStacksIgnoresEmptyPRAndDefaultBranchCommits(t *testing.T) {
	prs := []gh.PR{
		{Number: 10, BaseRefName: "main", BaseRefOID: "main001", HeadRefName: "empty-pr", HeadRefOID: "main001"},
		{Number: 11, BaseRefName: "synthetic-base", BaseRefOID: "merge001", BaseRefParents: []string{"main001", "other999"}, HeadRefName: "feat", HeadRefOID: "feat001"},
	}
	stacks := BuildStacksWithOptions(prs, StackOptions{DefaultBranch: "main"})
	if len(stacks) != 2 {
		t.Fatalf("empty PR on main falsely became stack parent: %#v", stacks)
	}
}

func TestBuildStacksAppliesOutOfBandParentLinksAndPreventsCycles(t *testing.T) {
	prs := []gh.PR{
		{Number: 2, BaseRefName: "synthetic-a", HeadRefName: "branch-a"},
		{Number: 1, BaseRefName: "main", HeadRefName: "root"},
	}
	stacks := BuildStacksWithOptions(prs, StackOptions{
		DefaultBranch:  "main",
		ParentByNumber: map[int]int{2: 1},
	})
	if len(stacks) != 1 || len(stacks[0].Entries) != 2 || stacks[0].Entries[0].PR.Number != 1 || stacks[0].Entries[1].PR.Number != 2 {
		t.Fatalf("out-of-band parent = %#v", stacks)
	}

	// A cyclic hint must be ignored rather than creating a loop.
	cyclic := []gh.PR{
		{Number: 2, BaseRefName: "synthetic-a", HeadRefName: "branch-a"},
		{Number: 1, BaseRefName: "branch-a", HeadRefName: "root"},
	}
	stacks = BuildStacksWithOptions(cyclic, StackOptions{
		DefaultBranch:  "main",
		ParentByNumber: map[int]int{2: 1},
	})
	if len(stacks) != 1 || stacks[0].Entries[0].PR.Number != 2 || stacks[0].Entries[1].PR.Number != 1 {
		t.Fatalf("cyclic hint broke stack: %#v", stacks)
	}
}
