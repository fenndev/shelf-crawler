package export

import "sort"

// Cluster is one work being published: its editions (reserve ids) and the edition a new id would be anchored to.
type Cluster struct {
	Rids   []string
	Anchor string // representative edition, used when the cluster needs a new id
}

// IDResult is the outcome of AssignIDs.
type IDResult struct {
	IDs        []int          // per cluster, its public id
	Aliases    map[int]*int   // retired id -> surviving id (nil: no library holds it any more)
	NewAnchors map[int]string // ids created by this build
	RidID      map[string]int // edition -> id after this build (persist it)
	Next       int            // the next unused id
}

// AssignIDs gives every cluster a stable public id (docs/contract.md section 4).
//
//   - A cluster that contains the anchor edition of an id keeps that id; when it contains several anchors (two works merged),
//     the lowest id survives and the others become aliases of it.
//   - An id whose anchor edition is no longer published goes to the cluster holding most of its other editions, if that
//     cluster has no anchored id of its own.
//   - Everything else gets a new id, anchored to the cluster's representative edition.
//   - Every id ever issued is either live or listed in Aliases: pointing at the cluster that now holds its anchor, or nil.
//
// anchor and ridID are the state from earlier builds. Before the first v2 build the caller seeds them from the v1 index
// (SeedFromV1), so today's book ids stay valid. Clusters are processed in order, so the result is deterministic.
func AssignIDs(clusters []Cluster, anchor map[int]string, ridID map[string]int) IDResult {
	res := IDResult{IDs: make([]int, len(clusters)), Aliases: map[int]*int{}, NewAnchors: map[int]string{}, RidID: map[string]int{}}
	ridCluster := map[string]int{}
	for ci, c := range clusters {
		for _, r := range c.Rids {
			ridCluster[r] = ci
		}
	}
	next := 1
	for id := range anchor {
		next = max(next, id+1)
	}
	for _, id := range ridID {
		next = max(next, id+1)
	}
	ids := make([]int, 0, len(anchor))
	for id := range anchor {
		ids = append(ids, id)
	}
	sort.Ints(ids)

	// 1. anchored claims: lowest anchored id per cluster wins
	claimed := map[int]int{} // id -> cluster
	for _, id := range ids {
		ci, ok := ridCluster[anchor[id]]
		if !ok {
			continue
		}
		if res.IDs[ci] == 0 {
			res.IDs[ci] = id
			claimed[id] = ci
		}
	}
	// 2. ids whose anchor is gone: each goes to the cluster holding most of its editions, compared across every cluster
	// without an id yet (ties: the lower id, then the earlier cluster). Strongest claims are settled first.
	type claim struct{ id, ci, n int }
	var claims []claim
	{
		votes := map[[2]int]int{}
		for ci, c := range clusters {
			if res.IDs[ci] != 0 {
				continue
			}
			for _, r := range c.Rids {
				id, ok := ridID[r]
				if !ok {
					continue
				}
				if _, live := ridCluster[anchor[id]]; live && anchor[id] != "" {
					continue // its anchor is published elsewhere: that cluster owns it
				}
				if _, taken := claimed[id]; !taken {
					votes[[2]int{id, ci}]++
				}
			}
		}
		for k, n := range votes {
			claims = append(claims, claim{k[0], k[1], n})
		}
		sort.Slice(claims, func(a, b int) bool {
			x, y := claims[a], claims[b]
			if x.n != y.n {
				return x.n > y.n
			}
			if x.id != y.id {
				return x.id < y.id
			}
			return x.ci < y.ci
		})
	}
	for _, c := range claims {
		if res.IDs[c.ci] != 0 {
			continue
		}
		if _, taken := claimed[c.id]; taken {
			continue
		}
		res.IDs[c.ci] = c.id
		claimed[c.id] = c.ci
	}
	// 3. new ids
	for ci, c := range clusters {
		if res.IDs[ci] == 0 {
			res.IDs[ci] = next
			a := c.Anchor
			if a == "" && len(c.Rids) > 0 {
				a = c.Rids[0]
			}
			res.NewAnchors[next] = a
			claimed[next] = ci
			next++
		}
	}
	// 4. aliases for every issued id that is not live
	known := map[int]bool{}
	for id := range anchor {
		known[id] = true
	}
	idRids := map[int][]string{}
	for r, id := range ridID {
		known[id] = true
		idRids[id] = append(idRids[id], r)
	}
	for id := range known {
		if _, live := claimed[id]; live {
			continue
		}
		var target *int
		if ci, ok := ridCluster[anchor[id]]; ok && anchor[id] != "" {
			t := res.IDs[ci]
			target = &t
		} else {
			votes := map[int]int{}
			for _, r := range idRids[id] {
				if ci, ok := ridCluster[r]; ok {
					votes[ci]++
				}
			}
			bestC, bestN := -1, 0
			for ci, n := range votes {
				if n > bestN || (n == bestN && ci < bestC) {
					bestC, bestN = ci, n
				}
			}
			if bestC >= 0 {
				t := res.IDs[bestC]
				target = &t
			}
		}
		res.Aliases[id] = target
	}
	for ci, c := range clusters {
		for _, r := range c.Rids {
			res.RidID[r] = res.IDs[ci]
		}
	}
	res.Next = next
	return res
}

// SeedFromV1 turns v1 book ids into the initial id state: each book's id is anchored to its representative edition and owns
// all its editions. books maps v1 book id -> its editions, representative first.
func SeedFromV1(books map[int][]string) (map[int]string, map[string]int) {
	anchor, ridID := map[int]string{}, map[string]int{}
	for id, rids := range books {
		if len(rids) == 0 {
			continue
		}
		anchor[id] = rids[0]
		for _, r := range rids {
			ridID[r] = id
		}
	}
	return anchor, ridID
}
