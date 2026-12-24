package manifest

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// CopyFile declares a file copy from a project into the workspace root.
type CopyFile struct {
	Src  string `xml:"src,attr"`
	Dest string `xml:"dest,attr"`
}

// LinkFile declares a symlink from a project into the workspace root.
type LinkFile struct {
	Src  string `xml:"src,attr"`
	Dest string `xml:"dest,attr"`
}

// Remote represents a manifest <remote> definition.
type Remote struct {
	Name     string `xml:"name,attr"`
	Fetch    string `xml:"fetch,attr"`
	Revision string `xml:"revision,attr"`
}

// Default represents a manifest <default> element.
type Default struct {
	Remote     string `xml:"remote,attr"`
	Revision   string `xml:"revision,attr"`
	SyncC      string `xml:"sync-c,attr"`
	CloneDepth string `xml:"clone-depth,attr"`
}

// Project is a resolved project entry ready to sync.
type Project struct {
	Name       string
	Path       string
	RemoteName string
	RemoteURL  string
	Revision   string
	CloneDepth int
	SyncC      bool
	Groups     string
	CopyFiles  []CopyFile
	LinkFiles  []LinkFile
}

// Manifest is the resolved set of remotes and projects.
type Manifest struct {
	Remotes  map[string]Remote
	Default  Default
	Projects []Project
}

// DefaultGroups matches git-repo's common Linux ROM sync filter, skipping
// mips, darwin (macOS), and notdefault projects by default to save space.
const DefaultGroups = "default,-mips,-darwin,-notdefault"

// ParseOptions controls manifest resolution.
type ParseOptions struct {
	// ManifestURL is the origin URL of the manifest repository, used to
	// resolve relative remote fetch URLs such as fetch="..".
	ManifestURL string
	// Groups is a comma-separated git-repo group filter (e.g.
	// "default,-mips,-darwin,-notdefault" or "all"). When empty, DefaultGroups
	// is used unless IncludeNotDefault is true.
	Groups string
	// IncludeNotDefault includes projects tagged with groups="notdefault"
	// (equivalent to Groups: "all" when Groups is empty).
	IncludeNotDefault bool
	// LocalManifestsDir points to .repo/local_manifests. If set and present,
	// all *.xml files in it are loaded in sorted order after the main manifest
	// (matching git-repo's local_manifests behavior).
	LocalManifestsDir string
}

type xmlProj struct {
	Name       string     `xml:"name,attr"`
	Path       string     `xml:"path,attr"`
	Remote     string     `xml:"remote,attr"`
	Revision   string     `xml:"revision,attr"`
	CloneDepth string     `xml:"clone-depth,attr"`
	SyncC      string     `xml:"sync-c,attr"`
	Groups     string     `xml:"groups,attr"`
	CopyFiles  []CopyFile `xml:"copyfile"`
	LinkFiles  []LinkFile `xml:"linkfile"`
}

type xmlRemove struct {
	Name string `xml:"name,attr"`
	Path string `xml:"path,attr"`
}

type xmlInc struct {
	Name string `xml:"name,attr"`
}

// ParseFile loads a manifest XML file using default options.
func ParseFile(manifestPath string) (*Manifest, error) {
	return ParseFileWithOptions(manifestPath, ParseOptions{})
}

// ParseFileWithOptions loads a manifest XML file and resolves all <include>
// (relative to the including file), <remove-project>, relative remote URLs,
// and default group filtering.
func ParseFileWithOptions(manifestPath string, opts ParseOptions) (*Manifest, error) {
	absPath, err := filepath.Abs(manifestPath)
	if err != nil {
		return nil, err
	}

	m := &Manifest{
		Remotes: make(map[string]Remote),
	}
	var rawProjects []xmlProj
	visited := make(map[string]bool)

	var walk func(file, extraGroup string) error
	walk = func(file, extraGroup string) error {
		clean, err := filepath.Abs(file)
		if err != nil {
			return err
		}
		if visited[clean] {
			return fmt.Errorf("manifest include cycle detected: %s", clean)
		}
		visited[clean] = true

		data, err := os.ReadFile(clean)
		if err != nil {
			return fmt.Errorf("read manifest %s: %w", clean, err)
		}

		currentDir := filepath.Dir(clean)
		dec := xml.NewDecoder(strings.NewReader(string(data)))
		for {
			tok, err := dec.Token()
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return fmt.Errorf("parse manifest %s: %w", clean, err)
			}
			se, ok := tok.(xml.StartElement)
			if !ok {
				continue
			}
			switch se.Name.Local {
			case "remote":
				var r Remote
				if err := dec.DecodeElement(&r, &se); err != nil {
					return err
				}
				if r.Name != "" {
					m.Remotes[r.Name] = r
				}
			case "default":
				var d Default
				if err := dec.DecodeElement(&d, &se); err != nil {
					return err
				}
				if d.Remote != "" {
					m.Default.Remote = d.Remote
				}
				if d.Revision != "" {
					m.Default.Revision = d.Revision
				}
				if d.SyncC != "" {
					m.Default.SyncC = d.SyncC
				}
				if d.CloneDepth != "" {
					m.Default.CloneDepth = d.CloneDepth
				}
			case "project":
				var p xmlProj
				if err := dec.DecodeElement(&p, &se); err != nil {
					return err
				}
				if extraGroup != "" {
					if p.Groups == "" {
						p.Groups = extraGroup
					} else if !hasGroup(p.Groups, extraGroup) {
						p.Groups += "," + extraGroup
					}
				}
				rawProjects = append(rawProjects, p)
			case "remove-project":
				var r xmlRemove
				if err := dec.DecodeElement(&r, &se); err != nil {
					return err
				}
				if r.Name != "" || r.Path != "" {
					rawProjects = filterOut(rawProjects, r.Name, r.Path)
				}
			case "include":
				var inc xmlInc
				if err := dec.DecodeElement(&inc, &se); err != nil {
					return err
				}
				if inc.Name != "" {
					incPath := filepath.Join(currentDir, inc.Name)
					if err := walk(incPath, extraGroup); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}

	if err := walk(absPath, ""); err != nil {
		return nil, err
	}

	// Load .repo/local_manifests/*.xml in sorted order after the main manifest,
	// matching git-repo's behavior.
	if opts.LocalManifestsDir != "" {
		entries, err := os.ReadDir(opts.LocalManifestsDir)
		if err == nil {
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".xml") {
					continue
				}
				localPath := filepath.Join(opts.LocalManifestsDir, entry.Name())
				localGroup := "local:" + strings.TrimSuffix(entry.Name(), ".xml")
				if err := walk(localPath, localGroup); err != nil {
					return nil, err
				}
			}
		}
	}

	groupSpec := strings.TrimSpace(opts.Groups)
	if groupSpec == "" {
		if opts.IncludeNotDefault {
			groupSpec = "all"
		} else {
			groupSpec = DefaultGroups
		}
	}

	for _, rp := range rawProjects {
		if rp.Name == "" {
			continue
		}
		if !matchesGroups(rp.Groups, groupSpec) {
			continue
		}
		pPath := rp.Path
		if pPath == "" {
			pPath = rp.Name
		}
		remName := rp.Remote
		if remName == "" {
			remName = m.Default.Remote
		}
		rem, ok := m.Remotes[remName]
		if !ok {
			return nil, fmt.Errorf("project %s references unknown remote %q", rp.Name, remName)
		}
		rev := rp.Revision
		if rev == "" {
			rev = rem.Revision
		}
		if rev == "" {
			rev = m.Default.Revision
		}
		depth := 0
		if dStr := rp.CloneDepth; dStr != "" {
			if d, err := strconv.Atoi(dStr); err == nil && d > 0 {
				depth = d
			}
		} else if dStr := m.Default.CloneDepth; dStr != "" {
			if d, err := strconv.Atoi(dStr); err == nil && d > 0 {
				depth = d
			}
		}
		syncC := rp.SyncC == "true" || (rp.SyncC == "" && m.Default.SyncC == "true")

		remoteURL := ResolveRemoteURL(opts.ManifestURL, rem.Fetch, rp.Name)
		m.Projects = append(m.Projects, Project{
			Name:       rp.Name,
			Path:       pPath,
			RemoteName: remName,
			RemoteURL:  remoteURL,
			Revision:   rev,
			CloneDepth: depth,
			SyncC:      syncC,
			Groups:     rp.Groups,
			CopyFiles:  rp.CopyFiles,
			LinkFiles:  rp.LinkFiles,
		})
	}

	return m, nil
}

func hasGroup(groups, target string) bool {
	for _, g := range strings.Split(groups, ",") {
		if strings.TrimSpace(g) == target {
			return true
		}
	}
	return false
}

// matchesGroups implements git-repo style comma-separated group filtering.
// Negative tokens (e.g. "-mips", "-darwin", "-notdefault") take precedence
// over positive tokens. Matching git-repo semantics, any project without the
// "notdefault" group implicitly belongs to "default".
func matchesGroups(projectGroups, spec string) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return true
	}
	var include, exclude []string
	for _, raw := range strings.Split(spec, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		if strings.HasPrefix(tok, "-") {
			if name := strings.TrimSpace(tok[1:]); name != "" {
				exclude = append(exclude, name)
			}
		} else {
			include = append(include, tok)
		}
	}
	for _, ex := range exclude {
		if ex == "all" || hasGroup(projectGroups, ex) {
			return false
		}
	}
	if len(include) == 0 {
		return true
	}
	for _, inc := range include {
		if inc == "all" {
			return true
		}
		if inc == "default" && !hasGroup(projectGroups, "notdefault") {
			return true
		}
		if hasGroup(projectGroups, inc) {
			return true
		}
	}
	return false
}

func filterOut(projects []xmlProj, name, pPath string) []xmlProj {
	out := projects[:0]
	for _, p := range projects {
		curPath := p.Path
		if curPath == "" {
			curPath = p.Name
		}
		nameMatch := name != "" && p.Name == name
		pathMatch := pPath != "" && curPath == pPath
		if name != "" && pPath != "" {
			if nameMatch && pathMatch {
				continue
			}
			out = append(out, p)
			continue
		}
		if nameMatch || pathMatch {
			continue
		}
		out = append(out, p)
	}
	return out
}

// ResolveRemoteURL combines a remote's fetch attribute (including relative
// values such as "..") with the project name, resolving relative fetches
// against manifestURL.
func ResolveRemoteURL(manifestURL, fetch, name string) string {
	fetch = strings.TrimSpace(fetch)
	name = strings.TrimLeft(name, "/")

	// Absolute remote URL (https://..., ssh://..., file://..., git://...)
	if u, err := url.Parse(fetch); err == nil && u.Scheme != "" {
		return strings.TrimRight(fetch, "/") + "/" + name
	}

	// Relative remote URL (e.g. fetch=".." or fetch=".")
	if manifestURL != "" {
		if base, err := url.Parse(manifestURL); err == nil && base.Scheme != "" {
			refPath := path.Clean(path.Join(path.Dir(base.Path), fetch))
			if !strings.HasPrefix(refPath, "/") {
				refPath = "/" + refPath
			}
			base.Path = refPath
			base.RawQuery = ""
			base.Fragment = ""
			resolved := strings.TrimRight(base.String(), "/")
			return resolved + "/" + name
		}
	}

	return strings.TrimRight(fetch, "/") + "/" + name
}
