package hls

import (
	"cmp"
	"errors"
	"slices"
)

// compareVariants orders by bandwidth, then by resolution.
func compareVariants(a, b Variant) int {
	return cmp.Or(cmp.Compare(a.Bandwidth, b.Bandwidth), cmp.Compare(a.Width*a.Height, b.Width*b.Height))
}

// Select returns the index of the variant chosen by q.
// Height picks the tallest variant not above q.Height, or the worst variant when all are taller.
func (m *Master) Select(q Quality) (int, error) {
	if len(m.Variants) == 0 {
		return 0, errors.New("playlist has no playable variants")
	}
	idx := make([]int, len(m.Variants))
	for i := range idx {
		idx[i] = i
	}
	byQuality := func(a, b int) int { return compareVariants(m.Variants[a], m.Variants[b]) }
	switch q.Kind {
	case QualityWorst:
		return slices.MinFunc(idx, byQuality), nil
	case QualityHeight:
		fit := slices.DeleteFunc(slices.Clone(idx), func(i int) bool {
			h := m.Variants[i].Height
			return h <= 0 || h > q.Height
		})
		if len(fit) == 0 {
			return slices.MinFunc(idx, byQuality), nil
		}
		return slices.MaxFunc(fit, func(a, b int) int {
			return cmp.Or(cmp.Compare(m.Variants[a].Height, m.Variants[b].Height), byQuality(a, b))
		}), nil
	}
	return slices.MaxFunc(idx, byQuality), nil
}
