package store

import (
	"context"
	"slices"
	"strings"
	"time"
)

// DigestGroup summarizes sessions belonging to one project (or ungrouped).
type DigestGroup struct {
	Project  string
	Sessions []Hit
	Messages int
}

// DigestReport summarizes recent activity across every indexed agent.
type DigestReport struct {
	Since         time.Time
	TotalSessions int
	TotalMessages int
	ByAgent       map[string]int
	Groups        []DigestGroup
}

// Digest builds an activity summary of sessions updated on or after since.
func (s *Store) Digest(ctx context.Context, since time.Time) (DigestReport, error) {
	hits, err := s.List(ctx, Filter{Limit: 500})
	if err != nil {
		return DigestReport{}, err
	}
	rep := DigestReport{
		Since:   since,
		ByAgent: map[string]int{},
	}
	byProj := map[string]*DigestGroup{}
	for _, h := range hits {
		if !since.IsZero() && h.UpdatedAt.Before(since) {
			break
		}
		rep.TotalSessions++
		rep.TotalMessages += h.Messages
		rep.ByAgent[h.Agent]++
		proj := "(sem projeto)"
		if len(h.Projects) > 0 {
			proj = h.Projects[0]
		}
		g := byProj[proj]
		if g == nil {
			g = &DigestGroup{Project: proj}
			byProj[proj] = g
		}
		g.Sessions = append(g.Sessions, h)
		g.Messages += h.Messages
	}
	for _, g := range byProj {
		rep.Groups = append(rep.Groups, *g)
	}
	slices.SortFunc(rep.Groups, func(a, b DigestGroup) int {
		// Named projects first, ordered by session count desc, then name asc.
		aUn := a.Project == "(sem projeto)"
		bUn := b.Project == "(sem projeto)"
		if aUn != bUn {
			if aUn {
				return 1
			}
			return -1
		}
		if len(a.Sessions) != len(b.Sessions) {
			return len(b.Sessions) - len(a.Sessions)
		}
		return strings.Compare(a.Project, b.Project)
	})
	return rep, nil
}
