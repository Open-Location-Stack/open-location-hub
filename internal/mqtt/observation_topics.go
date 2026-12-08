package mqtt

import (
	"strings"
	"unicode/utf8"
)

const (
	locationPublicationPrefix  = "/omlox/json/location_updates/pub/"
	proximityPublicationPrefix = "/omlox/json/proximity_updates/"
)

// LocationPublicationProvider reads the exact provider level of an inbound location topic.
func LocationPublicationProvider(topic string) (string, bool) {
	provider, ok := strings.CutPrefix(topic, locationPublicationPrefix)
	return provider, ok && literalTopicLevel(provider)
}

// ProximityPublicationIdentity reads the exact source and provider levels of an inbound proximity topic.
func ProximityPublicationIdentity(topic string) (source, provider string, ok bool) {
	levels, ok := strings.CutPrefix(topic, proximityPublicationPrefix)
	if !ok {
		return "", "", false
	}
	source, provider, ok = strings.Cut(levels, "/")
	return source, provider, ok && literalTopicLevel(source) && literalTopicLevel(provider)
}

func literalTopicLevel(level string) bool {
	return strings.TrimSpace(level) != "" && utf8.ValidString(level) && !strings.ContainsAny(level, "/+#\x00")
}
