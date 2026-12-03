package gui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ZioSHik/kinopub-gui/internal/app/kinopub"
	"github.com/ZioSHik/kinopub-gui/internal/domain"
	"github.com/ZioSHik/kinopub-gui/internal/lib/fsutil"
	"github.com/ZioSHik/kinopub-gui/internal/services/outputlayout"
)

// defaultUserAgent matches the CLI: Cloudflare's cf_clearance is bound to the
// UA that solved the challenge, so we default to a realistic Safari UA.
const defaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.4 Safari/605.1.15"

// errInvalidSettings marks a settings payload the user has to fix (a malformed
// path template), so the HTTP layer can answer 400 rather than 500. It is the
// prefix of the message the UI shows.
var errInvalidSettings = errors.New("invalid setting")

// Settings holds user-configurable GUI defaults persisted between sessions.
type Settings struct {
	// OutputPath is the default output folder; MovieOutputPath overrides it for
	// films, so a media library that keeps series and films apart (the usual
	// Plex/Jellyfin split) needs no manual switching per download. Empty means
	// "films go where everything else goes".
	OutputPath      string `json:"outputPath"`
	MovieOutputPath string `json:"movieOutputPath"`
	// WorkDir keeps a download's intermediate files out of the media library
	// while it runs. Empty = next to the final file (see domain.RunConfig).
	WorkDir string `json:"workDir"`
	// DirTemplate / NameTemplate are the default output-path templates offered
	// for every new download; the Movie* pair is offered instead when the item
	// is a film. Each download can override whichever pair the UI picked. See
	// services/outputlayout for the token syntax.
	DirTemplate       string `json:"dirTemplate"`
	NameTemplate      string `json:"nameTemplate"`
	MovieDirTemplate  string `json:"movieDirTemplate"`
	MovieNameTemplate string `json:"movieNameTemplate"`

	Quality       string   `json:"quality"`
	Container     string   `json:"container"`
	Concurrency   int      `json:"concurrency"`
	Retries       int      `json:"retries"`
	MinIntervalMS int      `json:"minIntervalMs"`
	Proxy         string   `json:"proxy"`
	Verbosity     string   `json:"verbosity"`
	NoChunked     bool     `json:"noChunked"`
	Theme         string   `json:"theme"`
	LibraryDirs   []string `json:"libraryDirs"`
	// MaxActiveJobs bounds how many downloads run at once; extra ones wait in a
	// reorderable queue. 0 means no limit (every download starts immediately,
	// the default), in which case the queue/priority controls never engage.
	MaxActiveJobs int `json:"maxActiveJobs"`
	// WatchIntervalMinutes is how often followed series are re-checked for new
	// episodes. 0 uses the default; the watcher clamps the rest (see watcher.go).
	WatchIntervalMinutes int `json:"watchIntervalMinutes"`
}

// outputDirEnv seeds the default output folder on a machine where the home
// directory is meaningless — a container, where "$HOME/Downloads/kinopub" would
// point at a path nobody mounted. Only the default: once the user picks a folder
// it is stored in gui.json and the variable is ignored.
const outputDirEnv = "KINOPUB_OUTPUT_DIR"

func defaultSettings() Settings {
	out := os.Getenv(outputDirEnv)
	if out == "" {
		if home, _ := os.UserHomeDir(); home != "" {
			out = filepath.Join(home, "Downloads", "kinopub")
		}
	}
	return Settings{
		OutputPath:        out,
		DirTemplate:       outputlayout.DefaultDirTemplate,
		NameTemplate:      outputlayout.DefaultNameTemplate,
		MovieDirTemplate:  outputlayout.DefaultMovieDirTemplate,
		MovieNameTemplate: outputlayout.DefaultMovieNameTemplate,

		Quality:     "1080p",
		Container:   "mkv",
		Concurrency: 2,
		Retries:     5,
		Verbosity:   "normal",
		// auto = follow the viewer's system setting; the UI also accepts
		// "light"/"dark" and treats anything else as auto.
		Theme:         "auto",
		LibraryDirs:   nil,
		MaxActiveJobs: 0, // unlimited by default — no behavior change until set

		WatchIntervalMinutes: defaultWatchIntervalMinutes,
	}
}

// settingsStore persists Settings as JSON next to the encrypted credentials.
type settingsStore struct {
	mu   sync.RWMutex
	cur  Settings
	path string
}

func newSettingsStore() *settingsStore {
	s := &settingsStore{cur: defaultSettings()}
	if dir, err := configDir(); err == nil {
		s.path = filepath.Join(dir, "gui.json")
		s.load()
	}
	return s
}

func configDir() (string, error) {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "kinopub"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "kinopub"), nil
}

func (s *settingsStore) load() {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var loaded Settings
	if err := json.Unmarshal(data, &loaded); err != nil {
		return
	}
	// Merge over defaults so new fields keep sensible values.
	merged := defaultSettings()
	if loaded.OutputPath != "" {
		merged.OutputPath = loaded.OutputPath
	}
	// Empty is a real value here: it means "films share the default folder".
	merged.MovieOutputPath = loaded.MovieOutputPath
	// Empty means "work next to the output file".
	merged.WorkDir = loaded.WorkDir
	// An empty template means "never set" (or a config file written before
	// templates existed), so the default stands.
	if loaded.DirTemplate != "" {
		merged.DirTemplate = loaded.DirTemplate
	}
	if loaded.NameTemplate != "" {
		merged.NameTemplate = loaded.NameTemplate
	}
	if loaded.MovieDirTemplate != "" {
		merged.MovieDirTemplate = loaded.MovieDirTemplate
	}
	if loaded.MovieNameTemplate != "" {
		merged.MovieNameTemplate = loaded.MovieNameTemplate
	}
	if loaded.Quality != "" {
		merged.Quality = loaded.Quality
	}
	if loaded.Container != "" {
		merged.Container = loaded.Container
	}
	if loaded.Concurrency > 0 {
		merged.Concurrency = loaded.Concurrency
	}
	if loaded.Retries > 0 {
		merged.Retries = loaded.Retries
	}
	merged.MinIntervalMS = loaded.MinIntervalMS
	merged.Proxy = loaded.Proxy
	if loaded.Verbosity != "" {
		merged.Verbosity = loaded.Verbosity
	}
	merged.NoChunked = loaded.NoChunked
	if loaded.Theme != "" {
		merged.Theme = loaded.Theme
	}
	merged.LibraryDirs = loaded.LibraryDirs
	merged.MaxActiveJobs = loaded.MaxActiveJobs
	if merged.MaxActiveJobs < 0 {
		merged.MaxActiveJobs = 0
	}
	if merged.MaxActiveJobs > 16 {
		merged.MaxActiveJobs = 16
	}
	s.cur = merged
}

func (s *settingsStore) get() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cur
}

func (s *settingsStore) save(in Settings) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Validate / clamp.
	// A bad template is rejected outright rather than silently reset: the user
	// would otherwise only discover the typo by finding files in the wrong place.
	tmpls := []struct {
		field *string
		def   string
		label string
	}{
		{&in.DirTemplate, outputlayout.DefaultDirTemplate, "series folder template"},
		{&in.NameTemplate, outputlayout.DefaultNameTemplate, "series file-name template"},
		{&in.MovieDirTemplate, outputlayout.DefaultMovieDirTemplate, "movie folder template"},
		{&in.MovieNameTemplate, outputlayout.DefaultMovieNameTemplate, "movie file-name template"},
	}
	for _, t := range tmpls {
		*t.field = strings.TrimSpace(*t.field)
		if *t.field == "" {
			*t.field = t.def
		}
		if err := outputlayout.ValidateTemplate(*t.field); err != nil {
			return s.cur, fmt.Errorf("%w: %s: %s", errInvalidSettings, t.label, err)
		}
	}
	if in.Concurrency < 1 {
		in.Concurrency = 1
	}
	if in.Concurrency > 16 {
		in.Concurrency = 16
	}
	if in.Retries < 0 {
		in.Retries = 0
	}
	if in.MinIntervalMS < 0 {
		in.MinIntervalMS = 0
	}
	if in.Container != "mp4" {
		in.Container = "mkv"
	}
	if in.MaxActiveJobs < 0 {
		in.MaxActiveJobs = 0
	}
	// 0 keeps the default; anything else is clamped to the range the watcher
	// accepts, so the field shows the interval that will actually be used.
	if in.WatchIntervalMinutes != 0 {
		if in.WatchIntervalMinutes < minWatchIntervalMinutes {
			in.WatchIntervalMinutes = minWatchIntervalMinutes
		}
		if in.WatchIntervalMinutes > maxWatchIntervalMinutes {
			in.WatchIntervalMinutes = maxWatchIntervalMinutes
		}
	}
	if in.MaxActiveJobs > 16 {
		in.MaxActiveJobs = 16
	}
	s.cur = in
	if s.path == "" {
		return s.cur, nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return s.cur, err
	}
	data, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		return s.cur, err
	}
	// Atomic, and 0600.
	//
	// 0600 because this file carries the kino.pub-facing settings and the
	// output paths, and on the Pi /config lives in a volume other containers
	// can be pointed at; the proxy URL in it can carry credentials. Nothing
	// but this process needs to read it.
	//
	// Atomic for two reasons. A crash between truncate and write left an
	// empty or half-written gui.json, and the loader treats that as "no
	// settings" — every folder and template back to the default. And
	// os.WriteFile does NOT change the mode of a file that already exists, so
	// the 0600 above would have been a promise kept only on fresh installs:
	// the file already sitting in the volume would have stayed 0644 forever.
	// Writing a new file and renaming it over the old one fixes both.
	return s.cur, fsutil.AtomicWrite(s.path, data, 0o600)
}

// AudioSpecDTO is one exact audio-track selection rule sent by the GUI picker:
// keep a track that contains every Require token and none of the Forbid tokens.
type AudioSpecDTO struct {
	Require []string `json:"require"`
	Forbid  []string `json:"forbid"`
}

// RunRequest is the JSON body the UI sends to start a download or run a preview.
type RunRequest struct {
	URL        string `json:"url"`
	OutputPath string `json:"outputPath"`
	// DirTemplate / NameTemplate override the saved defaults for this one
	// download; empty falls back to the built-in default layout.
	DirTemplate  string `json:"dirTemplate"`
	NameTemplate string `json:"nameTemplate"`
	// WorkDir for this run; the server fills it from the saved settings when the
	// request leaves it empty.
	WorkDir       string `json:"workDir"`
	Quality       string `json:"quality"`
	Container     string `json:"container"`
	Concurrency   int    `json:"concurrency"`
	Retries       int    `json:"retries"`
	MinIntervalMS int    `json:"minIntervalMs"`
	Proxy         string `json:"proxy"`
	Seasons       string `json:"seasons"`
	Episodes      string `json:"episodes"`
	// EpisodeKeys is an explicit per-episode selection from the series browser,
	// each formatted "S{season}E{episode}". When present it overrides Seasons /
	// Episodes so the exact picked set downloads.
	EpisodeKeys []string `json:"episodeKeys"`
	Audio       string   `json:"audio"`
	// AudioSpecs is an exact audio-track selection from the GUI picker. When
	// present it supersedes Audio: each spec keeps tracks containing all Require
	// tokens and none of the Forbid tokens, which precisely separates codec
	// variants of one voiceover (plain stereo vs. its AC3 5.1 sibling).
	AudioSpecs []AudioSpecDTO `json:"audioSpecs"`
	AudioMenu  bool           `json:"audioMenu"`
	Force      bool           `json:"force"`
	NoChunked  bool           `json:"noChunked"`
	DryRun     bool           `json:"dryRun"`
	FFmpegArgs string         `json:"ffmpegArgs"`
	// There is deliberately no ffmpegPath here. The binary to run is the
	// server's business, not the request's: a path from the body would turn
	// "start a download" into "run this program", and a session is all it would
	// take. ffmpeg is resolved from PATH (see app/kinopub.ApplyDefaults).
	UserAgent string `json:"userAgent"`
	Verbosity  string         `json:"verbosity"`
}

// buildRunConfig translates a RunRequest into a validated domain.RunConfig.
func buildRunConfig(req RunRequest) (domain.RunConfig, error) {
	cont := domain.ContainerMKV
	if req.Container == "mp4" {
		cont = domain.ContainerMP4
	}

	verb := domain.VerbosityNormal
	switch req.Verbosity {
	case "quiet":
		verb = domain.VerbosityQuiet
	case "verbose":
		verb = domain.VerbosityVerbose
	}

	seasonSel, err := kinopub.ParseSelection(req.Seasons)
	if err != nil {
		return domain.RunConfig{}, err
	}
	episodeSel, err := kinopub.ParseSelection(req.Episodes)
	if err != nil {
		return domain.RunConfig{}, err
	}
	selectedEpisodes, err := parseEpisodeKeys(req.EpisodeKeys)
	if err != nil {
		return domain.RunConfig{}, err
	}
	audioPref, err := kinopub.ParseAudioPreference(req.Audio)
	if err != nil {
		return domain.RunConfig{}, err
	}
	// An exact picker selection supersedes the substring filter.
	for _, s := range req.AudioSpecs {
		if len(s.Require) == 0 {
			continue
		}
		audioPref.Specs = append(audioPref.Specs, domain.AudioSpec{Require: s.Require, Forbid: s.Forbid})
	}

	ua := strings.TrimSpace(req.UserAgent)
	if ua == "" {
		ua = defaultUserAgent
	}

	var extraFFmpeg []string
	if req.FFmpegArgs != "" {
		extraFFmpeg = splitShellArgs(req.FFmpegArgs)
		if err := validateFFmpegArgs(extraFFmpeg); err != nil {
			return domain.RunConfig{}, err
		}
	}

	dirTmpl := strings.TrimSpace(req.DirTemplate)
	nameTmpl := strings.TrimSpace(req.NameTemplate)
	if dirTmpl == "" {
		dirTmpl = outputlayout.DefaultDirTemplate
	}
	if nameTmpl == "" {
		nameTmpl = outputlayout.DefaultNameTemplate
	}
	if err := outputlayout.ValidateTemplate(dirTmpl); err != nil {
		return domain.RunConfig{}, fmt.Errorf("folder template: %w", err)
	}
	if err := outputlayout.ValidateTemplate(nameTmpl); err != nil {
		return domain.RunConfig{}, fmt.Errorf("file-name template: %w", err)
	}

	cfg := domain.RunConfig{
		InputURL:         req.URL,
		OutputPath:       req.OutputPath,
		DirTemplate:      dirTmpl,
		NameTemplate:     nameTmpl,
		WorkDir:          strings.TrimSpace(req.WorkDir),
		MaxConcurrency:   req.Concurrency,
		MaxRetries:       req.Retries,
		MinIntervalMS:    req.MinIntervalMS,
		ProxyURL:         req.Proxy,
		Quality:          domain.Quality(req.Quality),
		Verbosity:        verb,
		Container:        cont,
		ForceRedownload:  req.Force,
		SeasonSel:        seasonSel,
		EpisodeSel:       episodeSel,
		SelectedEpisodes: selectedEpisodes,
		DryRun:           req.DryRun,
		UserAgent:        ua,
		FFmpegExtraArgs:  extraFFmpeg,
		NoChunked:        req.NoChunked,
		AudioPref:        audioPref,
		AudioMenu:        req.AudioMenu,
		UseAPI:           true,
	}

	kinopub.ApplyDefaults(&cfg)
	if err := kinopub.ValidateConfig(&cfg); err != nil {
		return domain.RunConfig{}, err
	}
	if cfg.AudioMenuTimeout == 0 {
		cfg.AudioMenuTimeout = 90 * time.Second
	}
	return cfg, nil
}

// parseEpisodeKeys parses "S{season}E{episode}" keys (as produced by the series
// browser) into domain.EpisodeKey values. Unparseable keys are an error.
func parseEpisodeKeys(keys []string) ([]domain.EpisodeKey, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	out := make([]domain.EpisodeKey, 0, len(keys))
	for _, k := range keys {
		var season, episode int
		if _, err := fmt.Sscanf(strings.TrimSpace(k), "S%dE%d", &season, &episode); err != nil {
			return nil, fmt.Errorf("invalid episode key %q", k)
		}
		out = append(out, domain.EpisodeKey{Season: season, Episode: episode})
	}
	return out, nil
}

// splitShellArgs splits a string into args respecting simple single/double
// quoting (mirrors the CLI helper for --ffmpeg-args).
func splitShellArgs(s string) []string {
	var args []string
	var cur []rune
	inSingle, inDouble := false, false
	flush := func() {
		if len(cur) > 0 {
			args = append(args, string(cur))
			cur = cur[:0]
		}
	}
	for _, r := range s {
		switch {
		case r == '\'' && !inDouble:
			inSingle = !inSingle
		case r == '"' && !inSingle:
			inDouble = !inDouble
		case (r == ' ' || r == '\t') && !inSingle && !inDouble:
			flush()
		default:
			cur = append(cur, r)
		}
	}
	flush()
	return args
}
