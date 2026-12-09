package edgecache

import (
	"context"
	"strings"
	"time"
)

// DefaultTagsHeader is the response header carrying space-separated
// Surrogate-Key tags.
const DefaultTagsHeader = "Surrogate-Key"

// TagIndex records which cache keys carry a Surrogate-Key tag. Implementations
// must tolerate repeated Add calls for the same key/tag.
type TagIndex interface {
	Add(ctx context.Context, key string, tags []string, ttl time.Duration) error
	Keys(ctx context.Context, tag string) ([]string, error)
	Remove(ctx context.Context, tag string) error
}

// parseTags splits space-separated Surrogate-Key values into a deduplicated
// list of tags.
func parseTags(values []string) []string {
	var tags []string
	seen := make(map[string]bool)
	for _, value := range values {
		for tag := range strings.FieldsSeq(value) {
			if tag == "" || seen[tag] {
				continue
			}
			seen[tag] = true
			tags = append(tags, tag)
		}
	}
	return tags
}
