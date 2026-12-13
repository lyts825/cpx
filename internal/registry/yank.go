package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"cpx/internal/model"
	"cpx/internal/platform"
)

type YankOptions struct {
	RegistryDir, RegistryName, SignKey, Revision, Apply string
	Undo                                                bool
}

type YankPlan struct {
	Registry string `json:"registry"`
	ID       string `json:"id"`
	From     bool   `json:"previously_yanked"`
	To       bool   `json:"yanked"`
	Index    string `json:"index_sha256"`
	Previous string `json:"previous_index_sha256"`
	Plan     string `json:"plan_sha256"`
	Applied  bool   `json:"applied"`
}

// Yank changes only the availability of a specific recipe to new solves.
// The release objects and earlier proofs remain addressable by locked clients.
func Yank(ctx context.Context, opt YankOptions) (_ YankPlan, resultErr error) {
	name, version, revision, ok := model.RegistryRevision(opt.Revision)
	if !ok || !safeComponent(name) || opt.RegistryDir == "" || opt.RegistryName != "" && !isRegistryName(opt.RegistryName) || opt.Apply != "" && !validDigest(opt.Apply) {
		return YankPlan{}, fmt.Errorf("USAGE: registry yank requires name@version#revision, --registry-dir and an optional --apply SHA256")
	}
	mirror, err := offlineDestination(opt.RegistryDir, nil)
	if err != nil {
		return YankPlan{}, err
	}
	info, err := os.Lstat(mirror)
	if err != nil || !info.IsDir() {
		return YankPlan{}, fmt.Errorf("USAGE: registry yank requires an existing local sparse directory")
	}
	p := sparsePack{name: opt.RegistryName, options: PackOptions{SignKey: opt.SignKey}}
	if err := p.loadSigningKey(mirror, nil); err != nil {
		return YankPlan{}, err
	}
	defer clear(p.key)
	release, acquired, err := platform.TryDirectoryLease(mirror)
	if err != nil {
		return YankPlan{}, err
	}
	if !acquired {
		return YankPlan{}, fmt.Errorf("WORKSPACE_BUSY: another publisher is using %s", mirror)
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	root, err := openPublicationRoot(mirror, info)
	if err != nil {
		return YankPlan{}, err
	}
	defer root.Close()
	config, body, err := p.readConfig(mirror)
	if err != nil {
		return YankPlan{}, err
	}
	if body == nil || !slices.Contains(config.Packages, name) {
		return YankPlan{}, fmt.Errorf("USAGE: %q is not a package in the sparse catalog", name)
	}
	path := sparseIndexPath(name)
	index, prev, err := p.readIndex(mirror, path, name)
	if err != nil {
		return YankPlan{}, err
	}
	i := slices.IndexFunc(index.Versions, func(v Version) bool { return v.Version == version && v.Revision == revision })
	if i < 0 {
		return YankPlan{}, fmt.Errorf("USAGE: no such revision %s/%s", p.name, opt.Revision)
	}
	v := &index.Versions[i]
	plan := YankPlan{Registry: p.name, ID: v.id(p.name), From: v.Yanked, To: !opt.Undo, Previous: digestBytes(prev)}
	next := prev
	if plan.To != plan.From {
		v.Yanked = plan.To
		next, err = p.encodeMetadata("index", name, index, maxSparseIndex)
		if err != nil {
			return YankPlan{}, err
		}
	}
	plan.Index = digestBytes(next)
	plan.Plan = digestBytes(fmt.Appendf(nil, "cpx-yank-v1\n%q\n%s\n%s\n%s\n%s\n%t", mirror, plan.ID, digestBytes(body), plan.Previous, plan.Index, plan.To))
	if opt.Apply == "" {
		return plan, nil
	}
	if opt.Apply != plan.Plan {
		return YankPlan{}, fmt.Errorf("WORKSPACE_CHANGED: registry yank preview has changed, review it again")
	}
	if err := ctx.Err(); err != nil {
		return YankPlan{}, err
	}
	if plan.To != plan.From {
		stage := ".cpx-pack-" + rand.Text()
		if err := root.Mkdir(stage, 0700); err != nil {
			return YankPlan{}, err
		}
		defer func() { resultErr = errors.Join(resultErr, root.RemoveAll(stage)) }()
		if p.key != nil {
			for _, proof := range [][]byte{prev, next} {
				file := filepath.FromSlash(SignatureProofPath(digestBytes(proof)))
				if err := publishSparseProof(root, mirror, stage, file, proof); err != nil {
					return YankPlan{}, err
				}
			}
		}
		current, err := readMetadataFile(mirror, path, signedSize(maxSparseIndex))
		if err != nil || !bytes.Equal(current, prev) {
			return YankPlan{}, fmt.Errorf("WORKSPACE_CHANGED: package index changed")
		}
		current, err = readMetadataFile(mirror, "config.json", signedSize(maxSparseConfig))
		if err != nil || !bytes.Equal(current, body) {
			return YankPlan{}, fmt.Errorf("WORKSPACE_CHANGED: registry config changed")
		}
		if err := publishSparseIndex(ctx, root, mirror, stage, path, prev, next, body, body); err != nil {
			return YankPlan{}, err
		}
	}
	plan.Applied = true
	return plan, nil
}
