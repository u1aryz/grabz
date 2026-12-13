// Package hls downloads HLS streams. Only the quality selector exists so far.
package hls

import (
	"fmt"
	"strconv"
	"strings"
)

// QualityKind is how a variant is chosen.
type QualityKind int

// Quality kinds. The zero value selects the best variant.
const (
	QualityBest QualityKind = iota
	QualityWorst
	QualityHeight
)

// Quality is the parsed --quality flag.
type Quality struct {
	Kind QualityKind
	// Height is the maximum variant height when Kind is QualityHeight.
	Height int
}

// ParseQuality parses best, worst or a positive pixel height.
func ParseQuality(s string) (Quality, error) {
	switch strings.ToLower(s) {
	case "best":
		return Quality{Kind: QualityBest}, nil
	case "worst":
		return Quality{Kind: QualityWorst}, nil
	}
	h, err := strconv.Atoi(s)
	if err != nil || h <= 0 {
		return Quality{}, fmt.Errorf("invalid quality %q (want best, worst or a height such as 720)", s)
	}
	return Quality{Kind: QualityHeight, Height: h}, nil
}
