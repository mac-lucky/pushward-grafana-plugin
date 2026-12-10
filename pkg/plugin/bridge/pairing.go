package bridge

import "time"

// How an alert's pushes pair up in the PushWard apps.
//
// The apps count an alert as firing while the newest notification under its
// alert name and instance key (pushIdentity.key: the first of instanceLabels
// set, else the fingerprint) has a body that does not start with Resolved
// and the dot separator. The plugin pushes once when an alert name starts
// firing and once when it resolves, so every push about the alert goes out
// with one identity, the instance labels and fingerprint of its firing push
// (alert.pushedAs), and the resolved push lands under the key the firing
// push did.
//
// The plugin keeps the identity only while it runs (a settings save starts
// it anew): in alertState.pushedAs while the alert is tracked, in
// Bridge.pushedNoActivity while its push went out without a Live Activity,
// and in Bridge.standing once End, the stale sweep or a resolve in a payload
// that fires the alert name again left its push on the devices untracked. The
// resolve that answers the push drops it, and a firing alert tracked under
// the key again takes it over. A firing push that lands once its alert is no
// longer kept under the push's instance key (its resolve overtook it, and
// the alert may fire again under another instance) gets a resolved row
// after it (endPushIfGone).
//
// A firing push the plugin kept no identity of (one sent before a settings
// save, a restart or an upgrade, or under an activity ended from the
// Activities page while untracked) may have named any instance that fired
// before the plugin started (Bridge.started), and once a resolve or End
// finds the alert untracked with no identity kept (answers.unknown), any
// instance at all. Each of those gets a resolved row when it resolves: the
// resolved notification added to the inbox without a push (sendResolvedRow),
// unless the resolved push went under its key. Bridge.answered holds, per
// alert slug, the instance keys answered since, so none gets two, and stops
// at answerCap: each row is a notification on the account's plan. A firing
// alert tracked under the slug again drops it.
//
// A webhook sends the rows it owes after everything else it sends (webhook),
// except a row the apps file under the same key as a firing push later in
// the webhook: that one goes just before the push, which has to be the
// newer.

// answerCap bounds the instances answered under one slug, and with them the
// resolved rows of one alert.
const answerCap = 32

// instanceLabels are the labels the apps tell the instances of one alert
// apart by, the first one set winning; with none set they go by the
// fingerprint.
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

// sameKey reports whether a resolve under id answers a push under key: id
// has that key, or is not known (nil), which the plugin takes for the same.
func sameKey(id *pushIdentity, key string) bool {
	return id == nil || id.key() == key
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

// withIdentity is a for a push about an alert whose firing push went out
// with id; a itself when id is nil (not known).
func (a alert) withIdentity(id *pushIdentity) alert {
	if id != nil {
		a.pushedAs = id
	}
	return a
}

// firingPush is an entry of Bridge.pushedNoActivity or Bridge.standing: when
// it was recorded, and the identity the alert's firing push went out with.
type firingPush struct {
	at time.Time
	as *pushIdentity
}

// answers is an entry of Bridge.answered: when it was made, whether the
// identity of the alert's firing push is unknown, and the instance keys
// answered under the slug since with a resolved push or row, at most
// answerCap of them.
type answers struct {
	at      time.Time
	unknown bool
	keys    map[string]struct{}
}

// markPushedNoActivity records in pushedNoActivity that the firing push of a,
// under key, went out without a Live Activity, and reports whether that is
// news. When it went out already, only the time is renewed: the identity
// stays the one of the push the devices got. The caller holds b.mu.
func (b *Bridge) markPushedNoActivity(key string, a alert) bool {
	if p, ok := b.pushedNoActivity[key]; ok {
		p.at = time.Now()
		b.pushedNoActivity[key] = p
		return false
	}
	makeRoom(b.pushedNoActivity, func(p firingPush) time.Time { return p.at })
	b.pushedNoActivity[key] = firingPush{at: time.Now(), as: identityOf(a)}
	return true
}

// markStanding records in standing that the firing push of the alert under
// key, which went out with identity as, still stands on the devices with
// nothing tracking it. The caller holds b.mu.
func (b *Bridge) markStanding(key string, as *pushIdentity) {
	if _, ok := b.standing[key]; !ok {
		makeRoom(b.standing, func(p firingPush) time.Time { return p.at })
	}
	b.standing[key] = firingPush{at: time.Now(), as: as}
}

// markUnknown records in answered that the identity of the firing push of
// the alert under slug is not known, forgetting the instances answered
// before. The caller holds b.mu.
func (b *Bridge) markUnknown(slug string) {
	if _, ok := b.answered[slug]; !ok {
		makeRoom(b.answered, func(v *answers) time.Time { return v.at })
	}
	b.answered[slug] = &answers{at: time.Now(), unknown: true, keys: make(map[string]struct{}, 1)}
}

// answersOf returns the entry of answered under slug, adding one whose
// identity is not unknown when there is none. The caller holds b.mu.
func (b *Bridge) answersOf(slug string) *answers {
	e := b.answered[slug]
	if e == nil {
		makeRoom(b.answered, func(v *answers) time.Time { return v.at })
		e = &answers{at: time.Now(), keys: make(map[string]struct{}, 1)}
		b.answered[slug] = e
	}
	return e
}

// answerUnknown reports whether the resolve of the instance id under slug is
// its first since the identity there became unknown, and records it. False
// when it is not unknown, or past answerCap (see add). The caller holds b.mu.
func (b *Bridge) answerUnknown(slug string, id *pushIdentity) bool {
	e := b.answered[slug]
	return e != nil && e.unknown && e.add(id.key())
}

// add records the instance key as answered and reports whether that is news.
// Past answerCap instances it records none and answers false, so the rows of
// one slug stop there.
func (e *answers) add(key string) bool {
	if _, ok := e.keys[key]; ok || len(e.keys) >= answerCap {
		return false
	}
	e.keys[key] = struct{}{}
	return true
}

// firedBefore reports whether a started firing, by its startsAt, before the
// plugin did: the plugin as it ran before (a settings save, a Grafana restart
// or an upgrade) may have sent its firing push under a's identity, which it
// no longer knows. A start time that does not parse says no.
func (b *Bridge) firedBefore(a alert) bool {
	t, err := time.Parse(time.RFC3339Nano, a.StartsAt)
	return err == nil && t.Before(b.started)
}

// unknownRow reports whether the resolve of a, untracked with no identity
// kept of its firing push, adds a resolved row under a's own identity, and
// records it: the identity under slug is unknown, or a fired before the
// plugin started, and the key of a is not answered yet. The caller holds
// b.mu.
func (b *Bridge) unknownRow(slug string, a alert) bool {
	if b.firedBefore(a) {
		return b.answersOf(slug).add(identityOf(a).key())
	}
	return b.answerUnknown(slug, identityOf(a))
}

// ownRow reports whether the resolve of a, whose resolved push or row goes
// under as (the kept identity of the firing push), owes a resolved row under
// a's own identity too, and records it: a fired before the plugin started,
// so the plugin as it ran before may have pushed under it, and nothing sent
// under the slug since answered its key. The key of as counts as answered.
// The caller holds b.mu.
func (b *Bridge) ownRow(slug string, a alert, as *pushIdentity) bool {
	if !b.firedBefore(a) {
		return false
	}
	e := b.answersOf(slug)
	if as != nil {
		e.add(as.key())
	}
	return e.add(identityOf(a).key())
}
