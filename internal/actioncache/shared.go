package actioncache

import (
	"context"
	"os"

	"cpx/internal/teamcache"
)

// The complete action key additionally covers the discovered header reads.
// Hash the normalized base separately so no raw commands, environment values
// or host paths need to be stored in a signed receipt.
func sharedAction(a Action, key string, base baseKey) teamcache.Action {
	return teamcache.Action{
		Key: digestName(key), Recipe: digestName(fingerprint("team-recipe/v1", base)),
		Kind: a.Kind, Target: a.Target, Profile: a.Profile,
	}
}

func (s store) sharedObject(digest string) string {
	return s.objectPath(digestPrefix + digest)
}

func (s store) fetchShared(ctx context.Context, a Action, key string, base baseKey) (outputManifest, bool, error) {
	objects, err := a.shared.Fetch(ctx, sharedAction(a, key, base), a.Outputs, s.sharedObject)
	if err != nil || len(objects) == 0 {
		return outputManifest{}, false, err
	}
	m := outputManifest{Key: key}
	for _, o := range objects {
		m.Outputs = append(m.Outputs, manifestEntry{Name: o.Name, Digest: digestPrefix + o.Digest, Mode: o.Mode})
	}
	return m, true, nil
}

func (s store) publishShared(ctx context.Context, a Action, m outputManifest, base baseKey) error {
	objects := make([]teamcache.Object, len(m.Outputs))
	for i, entry := range m.Outputs {
		info, err := os.Lstat(s.objectPath(entry.Digest))
		if err != nil {
			return err
		}
		objects[i] = teamcache.Object{Name: entry.Name, Digest: digestName(entry.Digest), Mode: entry.Mode, Size: info.Size()}
	}
	return a.shared.Publish(ctx, sharedAction(a, m.Key, base), a.Outputs, objects, s.sharedObject)
}
