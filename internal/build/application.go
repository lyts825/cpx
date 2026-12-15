package build

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"

	"github.com/klauspost/compress/zstd"
)

const (
	infoGenerator   = "cpx-info-v1"
	assetsGenerator = "cpx-assets-v1"
)

// Only the final consumer knows its selected target, features and dependency
// revisions. Never bake this information into a reusable package variant.
func (p *plan) bindApplication(target *model.Target, triple string) error {
	u := p.root
	var app, slots, embed bool
	u.visitCompileDependencies(func(dep *unit) {
		app = app || slices.Contains(dep.publicDefines, "CPX_APP_API=1")
		slots = slots || slices.Contains(dep.publicDefines, "CPX_FS_API=1")
		embed = embed || slices.Contains(dep.publicDefines, "CPX_EMBED_API=1")
	})
	if target.Embedded != nil && !embed {
		return fmt.Errorf("MANIFEST_INVALID: %s: [targets.assets] requires cpx/embed", u.key)
	}
	var generated []model.Generator
	info := func(name, header string) {
		generated = append(generated, model.Generator{
			Name: "cpx-" + name, Kind: infoGenerator, Outputs: []string{"cpx/detail/" + name + ".h"},
			Variables: map[string]string{"header": header},
		})
	}
	if app {
		info("application", p.applicationHeader(triple))
	}
	if slots && model.IsWASI(triple) {
		info("slots", slotsHeader(u.wasi))
	}
	if embed {
		assets := model.Generator{Name: "cpx-assets", Kind: assetsGenerator, Outputs: []string{"cpx/detail/assets.h"}}
		if target.Embedded != nil {
			assets.Inputs = target.Embedded.Files
			assets.Variables = map[string]string{"compression": target.Embedded.Compression}
		}
		generated = append(generated, assets)
	}
	for _, g := range generated {
		out := g.Outputs[0]
		for _, other := range u.generators {
			if other.Name == g.Name || slices.ContainsFunc(other.Outputs, func(file string) bool { return strings.EqualFold(file, out) }) {
				return fmt.Errorf("MANIFEST_INVALID: generator %q conflicts with %q", other.Name, out)
			}
		}
		for _, config := range u.configure {
			if strings.EqualFold(config.Header, out) {
				return fmt.Errorf("MANIFEST_INVALID: configured header conflicts with %q", out)
			}
		}
	}
	if len(generated) != 0 {
		u.generators = slices.Concat(u.generators, generated)
	}
	return nil
}

// Quote UTF-8 bytes as unambiguous C literals, even for non-ASCII asset names.
func cLiteral(value string) string {
	var out strings.Builder
	out.WriteByte('"')
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b < 32 || b >= 127 || b == '\\' || b == '"' || b == '?' {
			fmt.Fprintf(&out, "\\%03o", b)
		} else {
			out.WriteByte(b)
		}
	}
	out.WriteByte('"')
	return out.String()
}

func (p *plan) applicationHeader(triple string) string {
	var out strings.Builder
	u := p.root
	fmt.Fprintf(&out, "#pragma once\n#define CPX_APP_NAME %s\n#define CPX_APP_VERSION %s\n#define CPX_APP_TARGET %s\n#define CPX_APP_PROFILE %s\n",
		cLiteral(u.pkg), cLiteral(u.packageVersion), cLiteral(triple), cLiteral(p.profile.Name))
	out.WriteString("CPX_APP_DATA const cpx_dependency cpx_app_dependencies[] = {\n")
	deps := make(map[string]*unit)
	for _, dep := range p.units {
		if dep.nodeID != u.nodeID {
			deps[dep.pkg] = dep
		}
	}
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		d := deps[name]
		fmt.Fprintf(&out, "{%s,%s,%d},\n", cLiteral(name), cLiteral(d.packageVersion), d.packageRevision)
	}
	out.WriteString("{0,0,0}};\nCPX_APP_DATA const char * const cpx_app_features[] = {\n")
	for _, f := range p.graph.Nodes[p.graph.Root].Features {
		fmt.Fprintf(&out, "%s,\n", cLiteral(f))
	}
	out.WriteString("0};\n")
	return out.String()
}

// A declaration only limits what a slot can do. The VM separately decides
// which slots are mounted, and checks each operation on its directory handle.
func slotsHeader(permissions *model.WASIPermissions) string {
	var out strings.Builder
	out.WriteString("#pragma once\n#include <string.h>\nstatic inline int cpx_fs_declared(const char *slot) {\n(void)slot;\n")
	if permissions != nil {
		for _, caps := range []model.WASICapabilities{permissions.Required, permissions.Optional} {
			for level, group := range [][]string{caps.Read, caps.Write, caps.Manage} {
				for _, slot := range group {
					fmt.Fprintf(&out, "if (!strcmp(slot,%s)) return %d;\n", cLiteral(slot), level+1)
				}
			}
		}
	}
	out.WriteString("return 0;\n}\n")
	return out.String()
}

func expandEmbeddedAssets(ctx context.Context, u *unit, g *model.Generator) error {
	root, err := os.OpenRoot(u.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	names := map[string]string{}
	files := map[string]string{}
	for _, pattern := range g.Inputs {
		matches, prefix, err := platform.AssetMatches(ctx, root, pattern)
		if err != nil {
			return err
		}
		for _, file := range matches {
			if err := model.ValidateAssetFile(file); err != nil {
				return err
			}
			name := strings.TrimPrefix(file, prefix+"/")
			key := strings.ToLower(name)
			if prev, exists := names[key]; exists && prev != file {
				return fmt.Errorf("duplicate embedded name %q for %q and %q", name, prev, file)
			}
			if prev, exists := files[file]; exists && prev != name {
				return fmt.Errorf("conflicting names %q and %q for %q", prev, name, file)
			}
			names[key], files[file] = file, name
			if len(files) > 4096 {
				return fmt.Errorf("at most 4096 embedded files per target")
			}
		}
	}
	for _, other := range u.generators {
		for _, output := range other.Outputs {
			if _, found := files[output]; found {
				return fmt.Errorf("asset %q conflicts with a generated output", output)
			}
		}
	}
	g.Inputs = slices.Sorted(maps.Keys(files))
	g.Variables = maps.Clone(g.Variables)
	for file, name := range files {
		g.Variables["file/"+file] = name
	}
	return nil
}

func renderAssets(ctx context.Context, g model.Generator, inputs map[string][]byte) ([]byte, error) {
	var encoder *zstd.Encoder
	if g.Variables["compression"] == "zstd" {
		var err error
		encoder, err = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		defer encoder.Close()
	}
	type blob struct{ id, stored, compressed int }
	blobs := map[string]blob{}
	out := []byte("#pragma once\n")
	var index strings.Builder
	index.WriteString("CPX_ASSET_DATA cpx_asset cpx_asset_index[] = {\n")
	for _, file := range g.Inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw := inputs[file]
		hash := digest(string(raw))
		item, known := blobs[hash]
		if !known {
			data := raw
			if encoder != nil && len(raw) > 0 {
				if packed := encoder.EncodeAll(raw, nil); len(packed) < len(raw) {
					data, item.compressed = packed, 1
				}
			}
			item.id, item.stored = len(blobs), len(data)
			blobs[hash] = item
			out = fmt.Appendf(out, "CPX_ASSET_DATA unsigned char cpx_asset_%d[] = {\n", item.id)
			if len(data) == 0 {
				out = append(out, '0')
			}
			for i, b := range data {
				out = strconv.AppendUint(out, uint64(b), 10)
				out = append(out, ',')
				if i%32 == 31 {
					out = append(out, '\n')
				}
				if len(out) > maxGeneratorFile {
					return nil, fmt.Errorf("embedded asset header exceeds %d bytes", maxGeneratorFile)
				}
			}
			out = append(out, "};\n"...)
		}
		fmt.Fprintf(&index, "{%s,cpx_asset_%d,%d,%d,%s,%d},\n", cLiteral(g.Variables["file/"+file]), item.id, len(raw), item.stored, cLiteral(hash), item.compressed)
	}
	if encoder != nil {
		out = append(out, "#define CPX_ASSET_ZSTD 1\n"...)
	}
	index.WriteString("{0,0,0,0,0,0}};\n")
	return append(out, index.String()...), nil
}
