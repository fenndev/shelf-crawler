package export

import "testing"

func ip(i int) *int { return &i }

func check(t *testing.T, name string, got IDResult, ids []int, aliases map[int]*int) {
	t.Helper()
	for i, want := range ids {
		if got.IDs[i] != want {
			t.Errorf("%s: cluster %d got id %d, want %d", name, i, got.IDs[i], want)
		}
	}
	if len(got.Aliases) != len(aliases) {
		t.Errorf("%s: aliases %v, want %v", name, showAliases(got.Aliases), showAliases(aliases))
	}
	for k, v := range aliases {
		g, ok := got.Aliases[k]
		if !ok || (g == nil) != (v == nil) || (g != nil && *g != *v) {
			t.Errorf("%s: alias %d -> %v, want %v", name, k, showAliases(got.Aliases), showAliases(aliases))
		}
	}
}

func showAliases(m map[int]*int) map[int]int {
	out := map[int]int{}
	for k, v := range m {
		if v == nil {
			out[k] = -1
		} else {
			out[k] = *v
		}
	}
	return out
}

// state after a build, to feed the next one
func carry(anchor map[int]string, r IDResult) map[int]string {
	a := map[int]string{}
	for k, v := range anchor {
		a[k] = v
	}
	for k, v := range r.NewAnchors {
		a[k] = v
	}
	return a
}

func TestAssignIDs(t *testing.T) {
	// first build seeded from v1: books 5 (a,b) and 9 (c); a new cluster (d) gets 10
	anchor, ridID := SeedFromV1(map[int][]string{5: {"a", "b"}, 9: {"c"}})
	r := AssignIDs([]Cluster{{Rids: []string{"a", "b"}}, {Rids: []string{"c"}}, {Rids: []string{"d"}, Anchor: "d"}}, anchor, ridID)
	check(t, "seed", r, []int{5, 9, 10}, map[int]*int{})
	if r.NewAnchors[10] != "d" || r.Next != 11 {
		t.Fatalf("new anchors %v next %d", r.NewAnchors, r.Next)
	}

	// rebuilding the same clusters (in another order) gives the same ids
	anchor = carry(anchor, r)
	r2 := AssignIDs([]Cluster{{Rids: []string{"d"}}, {Rids: []string{"c"}}, {Rids: []string{"b", "a"}}}, anchor, r.RidID)
	check(t, "stable", r2, []int{10, 9, 5}, map[int]*int{})

	// merge: 5 and 9 become one work; the lower id survives, 9 redirects
	r3 := AssignIDs([]Cluster{{Rids: []string{"a", "b", "c"}}, {Rids: []string{"d"}}}, anchor, r2.RidID)
	check(t, "merge", r3, []int{5, 10}, map[int]*int{9: ip(5)})

	// split again: 9 comes back for its anchor edition
	r4 := AssignIDs([]Cluster{{Rids: []string{"a", "b"}}, {Rids: []string{"c"}}, {Rids: []string{"d"}}}, anchor, r3.RidID)
	check(t, "split", r4, []int{5, 9, 10}, map[int]*int{})

	// the anchor edition of 5 is withdrawn but b remains: 5 stays with b
	r5 := AssignIDs([]Cluster{{Rids: []string{"b"}}, {Rids: []string{"c"}}, {Rids: []string{"d"}}}, anchor, r4.RidID)
	check(t, "anchor withdrawn", r5, []int{5, 9, 10}, map[int]*int{})

	// the anchor edition returns as a work of its own: 5 follows its anchor, b gets a new id and keeps it on the next build
	anchor = carry(anchor, r5)
	r6 := AssignIDs([]Cluster{{Rids: []string{"c"}}, {Rids: []string{"d"}}, {Rids: []string{"b"}, Anchor: "b"}, {Rids: []string{"a"}, Anchor: "a"}}, anchor, r5.RidID)
	check(t, "re-add", r6, []int{9, 10, 11, 5}, map[int]*int{})
	anchor = carry(anchor, r6)
	r7 := AssignIDs([]Cluster{{Rids: []string{"a"}}, {Rids: []string{"b"}}, {Rids: []string{"c"}}, {Rids: []string{"d"}}}, anchor, r6.RidID)
	check(t, "re-add stable", r7, []int{5, 11, 9, 10}, map[int]*int{})

	// withdrawn everywhere: the id is retired with no target, and comes back if the edition returns
	r8 := AssignIDs([]Cluster{{Rids: []string{"a"}}, {Rids: []string{"b"}}, {Rids: []string{"d"}}}, anchor, r7.RidID)
	check(t, "withdrawn", r8, []int{5, 11, 10}, map[int]*int{9: nil})
	r9 := AssignIDs([]Cluster{{Rids: []string{"a"}}, {Rids: []string{"b"}}, {Rids: []string{"c"}}, {Rids: []string{"d"}}}, anchor, r8.RidID)
	check(t, "returns", r9, []int{5, 11, 9, 10}, map[int]*int{})
}

// An id whose anchor edition is gone goes to the cluster holding most of its editions, compared across all clusters,
// not to the first cluster that holds any (the case the contract audit found).
func TestOrphanGoesToMajority(t *testing.T) {
	anchor := map[int]string{7: "gone"}
	ridID := map[string]int{"a": 7, "b": 7, "c": 7}
	r := AssignIDs([]Cluster{{Rids: []string{"a"}, Anchor: "a"}, {Rids: []string{"b", "c"}, Anchor: "b"}}, anchor, ridID)
	if r.IDs[1] != 7 || r.IDs[0] == 7 {
		t.Fatalf("ids %v: 7 should follow its two editions in the second cluster", r.IDs)
	}
}
