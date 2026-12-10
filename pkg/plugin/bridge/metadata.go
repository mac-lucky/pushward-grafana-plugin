package bridge

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mac-lucky/pushward-integrations/shared/text"
)

// Caps on an alert push's metadata, the relay's: at most maxMetaEntries
// entries, keys cut to maxMetaKeyRunes and values to maxMetaValueRunes, and
// maxMetaBytes for all keys and values together, counted in bytes. The byte
// budget is the one that binds (20 values of 512 runes are over it), so an
// entry that no longer fits is left out instead of failing the push, and the
// entries that matter most go in first.
const (
	maxMetaEntries    = 20
	maxMetaKeyRunes   = 64
	maxMetaValueRunes = 512
	maxMetaBytes      = 8 * 1024
)

// metaLabels are the labels a push carries, in the order they take entries.
var metaLabels = []string{"alertname", "severity", "instance", "job", "job_name", "namespace", "cluster", "pod", "container", "service"}

// instanceLabels are the labels the apps tell the instances of one alert
// apart by, the first one set winning; with none set they go by the
// fingerprint. The newest push under an alert name and instance decides
// whether the apps show that instance firing.
var instanceLabels = []string{"instance", "pod", "job", "job_name", "container", "service", "namespace"}

// pushIdentity is what the apps file an alert push under besides the alert
// name: the alert's instanceLabels that are set, and its fingerprint.
type pushIdentity struct {
	labels      map[string]string
	fingerprint string
}

// key is what the apps tell the instance by: the first of its instanceLabels
// that is set, else its fingerprint.
func (id *pushIdentity) key() string {
	for _, k := range instanceLabels {
		if v := id.labels[k]; v != "" {
			return v
		}
	}
	return id.fingerprint
}

// identityOf is the identity a push about a goes out with: a.pushedAs when
// set, else a's own.
func identityOf(a alert) *pushIdentity {
	if a.pushedAs != nil {
		return a.pushedAs
	}
	id := &pushIdentity{fingerprint: a.Fingerprint}
	for _, k := range instanceLabels {
		if v := a.Labels[k]; v != "" {
			if id.labels == nil {
				id.labels = make(map[string]string, 1)
			}
			id.labels[k] = v
		}
	}
	return id
}

// alertMetadata is the metadata of a push about a, with the entries, values
// and caps of the PushWard relay's Grafana webhook for a single alert: the
// labels above, the fingerprint, each annotation as annotation_<name> in name
// order, starts_at in UTC, silence_url and generator_url (http and https only)
// and the values. Empty ones are left out, and nil means none.
//
// With a.pushedAs set, the instanceLabels and the fingerprint are those
// instead of a's own. The plugin pushes once per alert name: the firing push
// is about the instance that fired first, the resolved one about the instance
// that resolved last, or about nothing but the name when the backstop ends
// the alert. Under the firing push's identity the apps take the resolved push
// for the end of the alert the firing push started. A firing push carries an
// earlier one's identity when that one still stands (Bridge.standing).
func alertMetadata(a alert) map[string]string {
	labels, fingerprint := a.Labels, a.Fingerprint
	if id := a.pushedAs; id != nil {
		labels = make(map[string]string, len(a.Labels)+len(id.labels))
		for k, v := range a.Labels {
			if !slices.Contains(instanceLabels, k) {
				labels[k] = v
			}
		}
		maps.Copy(labels, id.labels)
		fingerprint = id.fingerprint
	}
	m := metaMap{m: make(map[string]string, maxMetaEntries)}
	for _, k := range metaLabels {
		m.add(k, labels[k])
	}
	m.add("fingerprint", fingerprint)
	for _, k := range slices.Sorted(maps.Keys(a.Annotations)) {
		m.add("annotation_"+k, a.Annotations[k])
	}
	m.add("starts_at", utcTimestamp(a.StartsAt))
	m.add("silence_url", text.SanitizeURL(a.SilenceURL))
	m.add("generator_url", text.SanitizeURL(a.GeneratorURL))
	m.add("values", alertValues(a))
	if len(m.m) == 0 {
		return nil
	}
	return m.m
}

// metaMap fills a metadata map within the caps above.
type metaMap struct {
	m     map[string]string
	bytes int
}

// add stores v under k, both cut to their caps, unless v is empty or the entry
// does not fit what is left. A later, shorter entry may still fit.
func (m *metaMap) add(k, v string) {
	if v == "" || len(m.m) >= maxMetaEntries {
		return
	}
	k = text.TruncateHard(k, maxMetaKeyRunes)
	// A kept value is at least one byte; checked before cutting v, which
	// walks the whole value, and annotations can run to kilobytes.
	if m.bytes+len(k)+1 > maxMetaBytes {
		return
	}
	v = text.TruncateHard(v, maxMetaValueRunes)
	if m.bytes+len(k)+len(v) > maxMetaBytes {
		return
	}
	m.m[k] = v
	m.bytes += len(k) + len(v)
}

// utcTimestamp is s, an RFC 3339 time, in UTC; s itself when it does not
// parse.
func utcTimestamp(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// alertValues is "B = 93.5, C = 1": a's values by name, in full decimal
// notation (1234567, not 1.234567e+06), or else Grafana's valueString.
func alertValues(a alert) string {
	if len(a.Values) == 0 {
		return a.ValueString
	}
	parts := make([]string, 0, len(a.Values))
	for _, k := range slices.Sorted(maps.Keys(a.Values)) {
		parts = append(parts, k+" = "+strconv.FormatFloat(a.Values[k], 'f', -1, 64))
	}
	return strings.Join(parts, ", ")
}
