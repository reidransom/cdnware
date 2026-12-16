package main

import (
	"bytes"
	"crypto/md5"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/bmatcuk/doublestar/v4"
	"gopkg.in/yaml.v3"
)

const hashLength = 8

//go:embed cdnware.example.toml
var defaultConfig []byte

// Config holds file-backed settings. Pointer fields distinguish omitted
// values from explicit empty values.
type Config struct {
	Cdn               *string   `toml:"cdn" yaml:"cdn" json:"cdn,omitempty"`
	SiteOrigin        *string   `toml:"site_origin" yaml:"site_origin" json:"site_origin,omitempty"`
	Src               *string   `toml:"src" yaml:"src" json:"src,omitempty"`
	Dest              *string   `toml:"dest" yaml:"dest" json:"dest,omitempty"`
	RevInclude        *[]string `toml:"rev_include" yaml:"rev_include" json:"rev_include,omitempty"`
	RevExclude        *[]string `toml:"rev_exclude" yaml:"rev_exclude" json:"rev_exclude,omitempty"`
	RewriteExtensions *[]string `toml:"rewrite_extensions" yaml:"rewrite_extensions" json:"rewrite_extensions,omitempty"`
	ExternalHosts     *[]string `toml:"external_hosts" yaml:"external_hosts" json:"external_hosts,omitempty"`
	GoogleFonts       *bool     `toml:"google_fonts" yaml:"google_fonts" json:"google_fonts,omitempty"`
}

type Settings struct {
	BaseDir           string
	Cdn               string
	SiteOrigin        string
	Namespace         *Namespace
	Src               string
	Dest              string
	RevInclude        []string
	RevExclude        []string
	RewriteExtensions []string
	ExternalHosts     []string
	GoogleFonts       bool
}

type asset struct {
	path string
	rel  string
	url  string
	mode fs.FileMode
}

type revisioner struct {
	baseDir           string
	srcDir            string
	destDir           string
	cdn               string
	siteOrigin        string
	assets            map[string]asset
	namespace         *Namespace
	excluded          map[string]string
	state             map[string]uint8
	result            map[string]string
	rewriteExtensions map[string]bool
	external          map[string]string
	externalBases     map[string]*url.URL
	googleStyles      bool
	stripGoogleHints  bool
}

func hashReader(reader io.Reader) (string, error) {
	hash := md5.New()
	if _, err := io.Copy(hash, reader); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil))[:hashLength], nil
}

func hashFile(path string) string {
	file, err := os.Open(path)
	check(err)
	defer file.Close()

	hash, err := hashReader(file)
	check(err)
	return hash
}

func hashBytes(content []byte) string {
	hash, err := hashReader(bytes.NewReader(content))
	check(err)
	return hash
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func revisionedName(rel, hash string) string {
	rel = filepath.Base(rel)
	ext := filepath.Ext(rel)
	stem := strings.TrimSuffix(rel, ext)
	if ext == "" {
		return stem + "." + hash
	}
	return stem + "." + hash + ext
}

func publicURL(cdn, path string) string {
	path = "/" + strings.TrimLeft(filepath.ToSlash(path), "/")
	if cdn == "" {
		return path
	}
	return strings.TrimRight(cdn, "/") + path
}

func isUnescapedAssetByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' ||
		b >= '0' && b <= '9' || b == '-' || b == '.' || b == '_' || b == '~' || b == '/'
}

// encodeAssetPath matches Takeoff core's encode_path: UTF-8 bytes, uppercase
// percent escapes, and only RFC 3986 unreserved bytes plus slash left literal.
func encodeAssetPath(path string) string {
	const hex = "0123456789ABCDEF"
	first, escapes := len(path), 0
	for i := range len(path) {
		if !isUnescapedAssetByte(path[i]) {
			if escapes == 0 {
				first = i
			}
			escapes++
		}
	}
	if escapes == 0 {
		return path
	}

	var encoded strings.Builder
	encoded.Grow(len(path) + 2*escapes)
	encoded.WriteString(path[:first])
	for i := first; i < len(path); i++ {
		b := path[i]
		if isUnescapedAssetByte(b) {
			encoded.WriteByte(b)
		} else {
			encoded.WriteByte('%')
			encoded.WriteByte(hex[b>>4])
			encoded.WriteByte(hex[b&15])
		}
	}
	return encoded.String()
}

func assetReferences(path string) []string {
	encoded := encodeAssetPath(path)
	if encoded == path {
		return []string{path}
	}
	return []string{encoded, path}
}

func newRevisioner(baseDir, cdn, srcDir, destDir string, revInclude, revExclude, rewriteExtensions []string) (*revisioner, error) {
	if filepath.Clean(srcDir) == filepath.Clean(destDir) {
		return nil, errors.New("source and destination directories must differ")
	}

	r := &revisioner{
		baseDir:           baseDir,
		srcDir:            filepath.Clean(srcDir),
		destDir:           filepath.Clean(destDir),
		cdn:               cdn,
		assets:            make(map[string]asset),
		state:             make(map[string]uint8),
		result:            make(map[string]string),
		rewriteExtensions: make(map[string]bool, len(rewriteExtensions)),
	}
	for _, extension := range rewriteExtensions {
		r.rewriteExtensions[extension] = true
	}
	if revInclude != nil || len(revExclude) != 0 {
		r.excluded = make(map[string]string)
	}

	sourceRoot := filepath.Join(baseDir, r.srcDir)
	err := filepath.WalkDir(sourceRoot, func(path string, entry fs.DirEntry, err error) error {
		if path == sourceRoot && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}

		rel, err := filepath.Rel(sourceRoot, path)
		if err != nil {
			return err
		}
		url := "/" + filepath.ToSlash(filepath.Join(r.srcDir, rel))
		// Never flatten private email inputs into a public CDN destination.
		if strings.Contains(url, "/_emails/") || strings.HasSuffix(url, "/_emails") {
			return nil
		}
		if filepath.ToSlash(rel) == "lib/.cdnware/state.json" {
			return nil
		}
		if revInclude != nil || len(revExclude) != 0 {
			name := strings.ToLower(filepath.ToSlash(rel))
			selected := revInclude == nil
			for _, pattern := range revInclude {
				if doublestar.MatchUnvalidated(pattern, name) {
					selected = true
					break
				}
			}
			if selected {
				for _, pattern := range revExclude {
					if doublestar.MatchUnvalidated(pattern, name) {
						selected = false
						break
					}
				}
			}
			if !selected {
				r.excluded[url] = rel
				return nil
			}
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		r.assets[url] = asset{path: path, rel: rel, url: url, mode: info.Mode()}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walking source assets: %w", err)
	}

	return r, nil
}

func (r *revisioner) isRewritableAsset(path string) bool {
	return r.rewriteExtensions[strings.ToLower(filepath.Ext(path))]
}

// Match a complete reference, never the suffix of another path or origin.
// Keep query strings and fragments outside the replacement span.
func referenceSpan(content, path []byte, siteOrigin string) (int, int) {
	for offset := 0; offset < len(content); {
		index := bytes.Index(content[offset:], path)
		if index < 0 {
			break
		}
		index += offset
		end := index + len(path)
		offset = index + 1
		if end < len(content) && isAssetPathByte(content[end]) {
			continue
		}
		if referenceStart(content, index) {
			return index, end
		}
		start := index - len(siteOrigin)
		if siteOrigin != "" && path[0] == '/' && start >= 0 && referenceStart(content, start) &&
			bytes.EqualFold(content[start:index], []byte(siteOrigin)) {
			return start, end
		}
	}
	return -1, -1
}

func referenceStart(content []byte, index int) bool {
	return index == 0 || strings.IndexByte(" \t\r\n\f\"'`(=,>", content[index-1]) >= 0
}

func isAssetPathByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' ||
		b >= '0' && b <= '9' || b >= 0x80 ||
		b == '.' || b == '_' || b == '-' || b == '/' || b == '~' || b == '%'
}

func replaceAssetReference(content, old, target []byte, siteOrigin string) []byte {
	var result []byte
	start := 0
	for start < len(content) {
		index, end := referenceSpan(content[start:], old, siteOrigin)
		if index < 0 {
			break
		}
		// Same-origin output must keep absolute metadata URLs absolute.
		if end-index > len(old) && bytes.HasPrefix(target, []byte("/")) && !bytes.HasPrefix(target, []byte("//")) {
			index = end - len(old)
		}
		if result == nil {
			result = make([]byte, 0, len(content)+len(target))
		}
		result = append(result, content[start:start+index]...)
		result = append(result, target...)
		start += end
	}
	if result == nil {
		return content
	}
	return append(result, content[start:]...)
}

type replacement struct {
	old string
	url string
}

func (r *revisioner) dependencies(current asset, content []byte) []replacement {
	replacements := make([]replacement, 0)
	currentDir := filepath.Dir(current.rel)

	for sourceURL, dependency := range r.assets {
		if dependency.url == current.url {
			continue
		}
		for _, reference := range assetReferences(sourceURL) {
			if index, _ := referenceSpan(content, []byte(reference), r.siteOrigin); index >= 0 {
				replacements = append(replacements, replacement{old: reference, url: dependency.url})
			}
		}

		rel, err := filepath.Rel(currentDir, dependency.rel)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		if !strings.HasPrefix(rel, ".") {
			rel = "./" + rel
		}
		for _, reference := range assetReferences(rel) {
			if index, _ := referenceSpan(content, []byte(reference), ""); index >= 0 {
				replacements = append(replacements, replacement{old: reference, url: dependency.url})
			}
		}
	}
	for sourceURL, relPath := range r.excluded {
		rel, err := filepath.Rel(currentDir, relPath)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		if !strings.HasPrefix(rel, ".") {
			rel = "./" + rel
		}
		for _, reference := range assetReferences(rel) {
			if index, _ := referenceSpan(content, []byte(reference), ""); index >= 0 {
				target := sourceURL
				if r.namespace != nil {
					target = encodeAssetPath(target)
				}
				replacements = append(replacements, replacement{old: reference, url: target})
			}
		}
	}

	sort.Slice(replacements, func(i, j int) bool {
		if len(replacements[i].old) == len(replacements[j].old) {
			return replacements[i].old < replacements[j].old
		}
		return len(replacements[i].old) > len(replacements[j].old)
	})
	return replacements
}

func (r *revisioner) writeAsset(sourceURL string) (string, error) {
	if r.state[sourceURL] == 2 {
		return r.result[sourceURL], nil
	}
	if r.state[sourceURL] == 1 {
		return "", fmt.Errorf("asset reference cycle involving %s", sourceURL)
	}

	current, ok := r.assets[sourceURL]
	if !ok {
		return "", fmt.Errorf("unknown asset %s", sourceURL)
	}
	r.state[sourceURL] = 1

	content, err := os.ReadFile(current.path)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", current.path, err)
	}
	rewritable := r.isRewritableAsset(current.path) || r.externalBases[current.url] != nil && r.rewriteExtensions[".css"]
	if rewritable && (strings.EqualFold(filepath.Ext(current.path), ".css") || r.externalBases[current.url] != nil) && len(r.external) != 0 {
		base := r.externalBases[current.url]
		content = rewriteCSS(content, func(raw string, _ bool) string {
			return externalReplacement(raw, base, r.external)
		})
	}
	if rewritable && strings.EqualFold(filepath.Ext(current.path), ".html") && len(r.external) != 0 {
		content = transformHTML(content, func(raw string, _ bool) string {
			return externalReplacement(raw, nil, r.external)
		})
	}
	if rewritable && r.stripGoogleHints && strings.EqualFold(filepath.Ext(current.path), ".html") {
		content = stripGooglePreconnect(content)
	}
	if rewritable {
		for _, replacement := range r.dependencies(current, content) {
			dependencyURL := replacement.url
			if _, selected := r.assets[replacement.url]; selected {
				dependencyURL, err = r.writeAsset(replacement.url)
				if err != nil {
					return "", err
				}
			}
			content = replaceAssetReference(content, []byte(replacement.old), []byte(dependencyURL), r.siteOrigin)
		}
	}

	hash := hashBytes(content)
	destRel := revisionedName(current.rel, hash)
	if r.googleStyles && filepath.Ext(current.rel) == ".bin" {
		if base := r.externalBases[current.url]; base != nil && googleOrigin(base, "fonts.googleapis.com") {
			destRel = revisionedName(current.rel+".css", hash)
		}
	}
	destPath := filepath.Join(r.baseDir, r.destDir, destRel)
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return "", fmt.Errorf("creating destination directory: %w", err)
	}
	file, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, current.mode.Perm())
	if errors.Is(err, fs.ErrExist) {
		existing, err := os.ReadFile(destPath)
		if err != nil {
			return "", fmt.Errorf("reading existing destination %s: %w", destPath, err)
		}
		if !bytes.Equal(existing, content) {
			return "", fmt.Errorf("conflicting flat destination %s for %s", destPath, sourceURL)
		}
	} else if err != nil {
		return "", fmt.Errorf("creating %s: %w", destPath, err)
	} else {
		_, writeErr := file.Write(content)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return "", fmt.Errorf("writing %s: %w", destPath, err)
		}
	}

	var url string
	if r.namespace != nil {
		url = r.namespace.CDNBaseURL + encodeAssetPath(destRel)
	} else {
		url = publicURL(r.cdn, filepath.Join(r.destDir, destRel))
	}
	r.result[sourceURL] = url
	r.state[sourceURL] = 2
	return url, nil
}

func (r *revisioner) revise() (map[string]string, error) {
	destination := filepath.Join(r.baseDir, r.destDir)
	if err := os.RemoveAll(destination); err != nil {
		return nil, fmt.Errorf("clearing destination: %w", err)
	}

	urls := make([]string, 0, len(r.assets))
	for url := range r.assets {
		urls = append(urls, url)
	}
	sort.Strings(urls)
	for _, url := range urls {
		if _, err := r.writeAsset(url); err != nil {
			// Do not leave a usable subset of a failed dependency graph.
			if cleanupErr := os.RemoveAll(destination); cleanupErr != nil {
				return nil, errors.Join(err, fmt.Errorf("clearing failed destination: %w", cleanupErr))
			}
			return nil, err
		}
	}
	return r.result, nil
}

func rev(baseDir, cdn, srcDir, destDir string) map[string]string {
	defaults, err := loadDefaultConfig()
	check(err)
	revisioner, err := newRevisioner(baseDir, cdn, srcDir, destDir, nil, nil, *defaults.RewriteExtensions)
	check(err)
	manifest, err := revisioner.revise()
	check(err)
	return manifest
}

func isReferenceSource(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".css", ".html", ".js", ".json", ".mjs", ".toml", ".webmanifest", ".xml":
		return true
	default:
		return false
	}
}

func repFile(path string, manifest map[string]string, siteOrigin string) error {
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	original := content

	keys := make([]string, 0, len(manifest))
	for sourceURL := range manifest {
		keys = append(keys, sourceURL)
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	for _, sourceURL := range keys {
		for _, reference := range assetReferences(sourceURL) {
			content = replaceAssetReference(content, []byte(reference), []byte(manifest[sourceURL]), siteOrigin)
		}
	}
	if bytes.Equal(content, original) {
		return nil
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return os.WriteFile(path, content, info.Mode().Perm())
}

func useman(manifest map[string]string, baseDir, srcDir, destDir, siteOrigin string) error {
	sourceRoot := filepath.Clean(filepath.Join(baseDir, srcDir))
	destinationRoot := filepath.Clean(filepath.Join(baseDir, destDir))

	return filepath.WalkDir(baseDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		cleanPath := filepath.Clean(path)
		if entry.IsDir() && (cleanPath == sourceRoot || cleanPath == destinationRoot) {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() || !isReferenceSource(path) {
			return nil
		}
		if err := repFile(path, manifest, siteOrigin); err != nil {
			return fmt.Errorf("rewriting %s: %w", path, err)
		}
		return nil
	})
}

func loadConfigFile(path string) (*Config, error) {
	if path == "" {
		return nil, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}
	cfg := &Config{}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".toml":
		err = toml.Unmarshal(data, cfg)
	case ".yaml", ".yml":
		err = yaml.Unmarshal(data, cfg)
	case ".json":
		err = json.Unmarshal(data, cfg)
	default:
		return nil, fmt.Errorf("unknown config format for %s (expected .toml/.yaml/.yml/.json)", path)
	}
	if err != nil {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}
	return cfg, nil
}

func loadDefaultConfig() (*Config, error) {
	cfg := &Config{}
	if err := toml.Unmarshal(defaultConfig, cfg); err != nil {
		return nil, fmt.Errorf("parsing embedded cdnware.example.toml: %w", err)
	}
	if cfg.Cdn == nil || cfg.Src == nil || cfg.Dest == nil || cfg.RewriteExtensions == nil {
		return nil, errors.New("embedded cdnware.example.toml must define cdn, src, dest, and rewrite_extensions")
	}
	return cfg, nil
}

func discoverConfig(siteroot string) string {
	names := []string{"cdnware.toml", "cdnware.yaml", "cdnware.yml", "cdnware.json"}
	dirs := []string{siteroot}
	if cwd, err := os.Getwd(); err == nil && cwd != siteroot {
		dirs = append(dirs, cwd)
	}
	for _, dir := range dirs {
		for _, name := range names {
			path := filepath.Join(dir, name)
			if _, err := os.Stat(path); err == nil {
				return path
			}
		}
	}
	return ""
}

type flagSet struct {
	fs                *flag.FlagSet
	cdn               string
	siteOrigin        string
	src               string
	dest              string
	revInclude        patternFlags
	revExclude        patternFlags
	rewriteExtensions patternFlags
	externalHosts     string
	configPath        string
	googleFonts       bool
	projectPath       string
	target            string
}

func mergeSettings(baseDir string, defaults, fileCfg *Config, fs *flagSet, explicit map[string]bool) (Settings, error) {
	settings := Settings{
		BaseDir: baseDir,
		Cdn:     *defaults.Cdn,
		Src:     *defaults.Src,
		Dest:    *defaults.Dest,
	}
	siteOrigin := defaults.SiteOrigin
	revInclude, revExclude := defaults.RevInclude, defaults.RevExclude
	rewriteExtensions := defaults.RewriteExtensions
	externalHosts := defaults.ExternalHosts
	googleFonts := defaults.GoogleFonts
	if fileCfg != nil {
		if fileCfg.Cdn != nil {
			settings.Cdn = *fileCfg.Cdn
		}
		if fileCfg.SiteOrigin != nil {
			siteOrigin = fileCfg.SiteOrigin
		}
		if fileCfg.Src != nil {
			settings.Src = *fileCfg.Src
		}
		if fileCfg.Dest != nil {
			settings.Dest = *fileCfg.Dest
		}
		if fileCfg.RevInclude != nil {
			revInclude = fileCfg.RevInclude
		}
		if fileCfg.RevExclude != nil {
			revExclude = fileCfg.RevExclude
		}
		if fileCfg.RewriteExtensions != nil {
			rewriteExtensions = fileCfg.RewriteExtensions
		}
		if fileCfg.ExternalHosts != nil {
			externalHosts = fileCfg.ExternalHosts
		}
		if fileCfg.GoogleFonts != nil {
			googleFonts = fileCfg.GoogleFonts
		}
	}
	if explicit["cdn"] {
		settings.Cdn = fs.cdn
	}
	if explicit["site-origin"] {
		siteOrigin = &fs.siteOrigin
	}
	if siteOrigin != nil && *siteOrigin != "" {
		u, err := url.Parse(*siteOrigin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || (u.Path != "" && u.Path != "/") || strings.ContainsAny(*siteOrigin, "?#") {
			return Settings{}, errors.New("site_origin must be an HTTP(S) origin without credentials, path, query, or fragment")
		}
		settings.SiteOrigin = strings.TrimSuffix(*siteOrigin, "/")
	}
	if explicit["src"] {
		settings.Src = fs.src
	}
	if explicit["dest"] {
		settings.Dest = fs.dest
	}
	if explicit["rev-include"] {
		entries := []string(fs.revInclude)
		if len(entries) == 1 && entries[0] == "" {
			entries = []string{}
		}
		revInclude = &entries
	}
	if explicit["rev-exclude"] {
		entries := []string(fs.revExclude)
		if len(entries) == 1 && entries[0] == "" {
			entries = []string{}
		}
		revExclude = &entries
	}
	if explicit["rewrite-ext"] {
		entries := []string(fs.rewriteExtensions)
		if len(entries) == 1 && entries[0] == "" {
			entries = []string{}
		}
		rewriteExtensions = &entries
	}
	if explicit["external-hosts"] {
		entries := strings.Split(fs.externalHosts, ",")
		externalHosts = &entries
	}
	if explicit["google-fonts"] {
		googleFonts = &fs.googleFonts
	}
	if googleFonts != nil {
		settings.GoogleFonts = *googleFonts
	}
	if revInclude != nil {
		var err error
		settings.RevInclude, err = parseRevPatterns(*revInclude, "rev_include")
		if err != nil {
			return Settings{}, err
		}
	}
	if revExclude != nil {
		var err error
		settings.RevExclude, err = parseRevPatterns(*revExclude, "rev_exclude")
		if err != nil {
			return Settings{}, err
		}
	}
	extensions, err := parseRewriteExtensions(*rewriteExtensions)
	if err != nil {
		return Settings{}, err
	}
	settings.RewriteExtensions = extensions
	if externalHosts != nil {
		var err error
		settings.ExternalHosts, err = parseExternalHosts(*externalHosts)
		if err != nil {
			return Settings{}, err
		}
	}
	return settings, nil
}

type patternFlags []string

func (patterns *patternFlags) String() string {
	return strings.Join(*patterns, ",")
}

func (patterns *patternFlags) Set(pattern string) error {
	*patterns = append(*patterns, pattern)
	return nil
}

func parseRevPatterns(entries []string, option string) ([]string, error) {
	patterns := make([]string, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		pattern := strings.ToLower(strings.TrimSpace(entry))
		if pattern == "" || strings.HasPrefix(pattern, "/") || strings.Contains(pattern, `\`) || !doublestar.ValidatePattern(pattern) {
			return nil, fmt.Errorf("invalid %s pattern %q: expected a relative glob with / separators", option, entry)
		}
		for _, part := range strings.Split(pattern, "/") {
			if part == "" || part == "." || part == ".." {
				return nil, fmt.Errorf("invalid %s pattern %q: expected a relative glob with / separators", option, entry)
			}
		}
		if seen[pattern] {
			return nil, fmt.Errorf("duplicate %s pattern %q", option, entry)
		}
		seen[pattern] = true
		patterns = append(patterns, pattern)
	}
	return patterns, nil
}

func parseRewriteExtensions(entries []string) ([]string, error) {
	extensions := make([]string, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		extension := strings.ToLower(strings.TrimSpace(entry))
		if len(extension) < 2 || extension[0] != '.' {
			return nil, fmt.Errorf("invalid rewrite extension %q: expected a file extension starting with .", entry)
		}
		for _, c := range extension[1:] {
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
				return nil, fmt.Errorf("invalid rewrite extension %q: expected a file extension starting with .", entry)
			}
		}
		if seen[extension] {
			return nil, fmt.Errorf("duplicate rewrite extension %q", entry)
		}
		seen[extension] = true
		extensions = append(extensions, extension)
	}
	return extensions, nil
}

func getUsage() string {
	return "Usage of cdnware:\n\n$ cdnware [OPTIONS] [SITEROOT]\n\nOptions accept -name or --name (for example, --src assets).\n"
}

func loadSettings(args []string) (Settings, error) {
	defaults, err := loadDefaultConfig()
	if err != nil {
		return Settings{}, err
	}
	fs := &flagSet{fs: flag.NewFlagSet("cdnware", flag.ContinueOnError)}
	fs.fs.StringVar(&fs.cdn, "cdn", *defaults.Cdn, "CDN base URL")
	fs.fs.StringVar(&fs.siteOrigin, "site-origin", "", "site origin for absolute asset URLs (e.g. https://example.com)")
	fs.fs.StringVar(&fs.src, "src", *defaults.Src, "source directory for assets, relative to SITEROOT")
	fs.fs.StringVar(&fs.dest, "dest", *defaults.Dest, "destination directory for revisioned assets, relative to SITEROOT")
	fs.fs.Var(&fs.revInclude, "rev-include", "glob of source-relative paths to revise (repeatable, e.g. **/*.css); empty revises nothing")
	fs.fs.Var(&fs.revExclude, "rev-exclude", "glob of source-relative paths not to revise (repeatable); empty excludes nothing")
	fs.fs.Var(&fs.rewriteExtensions, "rewrite-ext", "asset extension whose references are rewritten before hashing (repeatable, e.g. .css); empty disables asset rewriting")
	fs.fs.StringVar(&fs.externalHosts, "external-hosts", "", "comma-separated HTTPS hostnames allowed for external asset downloads (empty disables)")
	fs.fs.BoolVar(&fs.googleFonts, "google-fonts", false, "self-host Google Fonts stylesheets and font binaries")
	fs.fs.StringVar(&fs.configPath, "config", "", `Path to config file (.toml/.yaml/.yml/.json). Use "-" to disable auto-discovery.`)
	fs.fs.StringVar(&fs.projectPath, "project", "", "Path to shared project.toml (default CWD/project.toml)")
	fs.fs.StringVar(&fs.target, "target", "default", "Shared takeoff environment to prepare (no fallback)")
	fs.fs.Usage = func() {
		fmt.Println(getUsage())
		fmt.Println("Options:")
		fs.fs.PrintDefaults()
	}
	if err := fs.fs.Parse(args); err != nil {
		return Settings{}, err
	}

	baseDir := "."
	if fs.fs.NArg() > 0 {
		baseDir = fs.fs.Arg(0)
	}
	explicit := map[string]bool{}
	fs.fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	return resolveSettings(baseDir, defaults, fs, explicit)
}

func main() {
	settings, err := loadSettings(os.Args[1:])
	check(err)
	manifest, err := run(settings, http.DefaultClient)
	check(err)
	jsonData, err := json.MarshalIndent(manifest, "", "  ")
	check(err)
	fmt.Printf("%s\n", jsonData)
}
