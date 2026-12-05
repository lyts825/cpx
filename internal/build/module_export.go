package build

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"cpx/internal/model"
)

func (s *exportSnapshot) exportModules(p *plan, u *unit) ([]model.PrebuiltModule, error) {
	if p.modules == nil {
		return nil, nil
	}
	if u.prebuilt != nil {
		for _, module := range u.prebuilt.component.Modules {
			file, err := u.prebuilt.verifiedFile(module.Source)
			if err != nil {
				return nil, err
			}
			if err := s.addInput(file, module.Source, 0o644); err != nil {
				return nil, err
			}
		}
		return u.prebuilt.component.Modules, nil
	}
	wanted := make(map[string]bool)
	var require func(*moduleUnit)
	require = func(record *moduleUnit) {
		if record.source.unit != u || wanted[record.provides] {
			return
		}
		wanted[record.provides] = true
		for _, name := range record.requires {
			require(p.modules.providers[name])
		}
	}
	for _, record := range p.modules.order {
		if publicModule(record) {
			require(record)
		}
	}
	var modules []model.PrebuiltModule
	for _, record := range p.modules.order {
		if !wanted[record.provides] {
			continue
		}
		source := record.source.path
		rel, err := filepath.Rel(u.dir, source)
		if err != nil || !filepath.IsLocal(rel) {
			// Generated interface files may live outside the package directory.
			rel = path.Join("generated", digest(record.provides)[:16], filepath.Base(source))
		}
		switch strings.ToLower(filepath.Ext(rel)) {
		case ".cppm", ".ixx", ".mpp":
		default:
			rel += ".cppm"
		}
		destination := path.Join("share/cpx/modules", u.pkg, u.name, filepath.ToSlash(rel))
		if err := s.addInput(source, destination, 0o644); err != nil {
			return nil, fmt.Errorf("export module %s: %w", record.provides, err)
		}
		file := s.inputs[path.Join(exportViewFiles, destination)]
		if file.digest != p.moduleProducts[record.provides].sourceSHA256 {
			return nil, fmt.Errorf("WORKSPACE_CHANGED: exported source for module %s changed during the build", record.provides)
		}
		modules = append(modules, model.PrebuiltModule{
			Name: record.provides, Source: destination, SHA256: file.digest, Public: publicModule(record),
		})
	}
	return modules, nil
}
