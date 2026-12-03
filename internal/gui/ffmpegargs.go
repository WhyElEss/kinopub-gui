package gui

import (
	"fmt"
	"strings"
)

// Extra ffmpeg arguments are a power-user feature: buildRunConfig passes them
// through to downloader.BuildFFmpegArgs, which splices them into the ffmpeg
// command line verbatim. ffmpeg reads and writes any file the process can, so
// an unchecked list is a way to copy /config out or write anywhere under
// /media — over HTTP, with nothing but a session. The rules below keep the
// feature (encoder settings, filters, metadata) and take the file access away.
//
// Refused:
//   - an option that names a file or changes what ffmpeg reads;
//   - anything shaped like a path or a URL, including a value that assigns one
//     ("=/etc/passwd") and the filters that read a file by name (movie=, amovie=);
//   - a positional argument — one that is neither an option nor an option's
//     value, i.e. an extra INPUT or OUTPUT rather than a setting.
var deniedFFmpegOptions = map[string]bool{
	"-i":                  true,
	"-attach":             true,
	"-passlogfile":        true,
	"-protocol_whitelist": true,
	"-safe":               true,
}

// ffmpegProtocolPrefixes are ffmpeg protocol names that turn an argument into a
// resource reference rather than a value.
var ffmpegProtocolPrefixes = []string{
	"file:", "pipe:", "fd:", "concat:", "data:", "subfile:", "cache:", "async:",
	"crypto:", "http:", "https:", "tcp:", "udp:", "unix:", "ftp:", "sftp:",
	"rtp:", "rtmp:", "srt:", "tls:",
}

// pathLikeFFmpegArg reports whether an argument references a file, a URL or a
// stream rather than carrying a setting.
func pathLikeFFmpegArg(arg string) bool {
	if arg == "" {
		return false
	}
	lower := strings.ToLower(arg)
	switch {
	case strings.HasPrefix(arg, "/"), strings.HasPrefix(arg, `\`):
		return true
	case strings.HasPrefix(arg, "./"), strings.HasPrefix(arg, "../"), strings.HasPrefix(arg, "~"):
		return true
	case strings.Contains(arg, "://"):
		return true
	// A value that assigns an absolute path, e.g. "stats_file=/tmp/x".
	case strings.Contains(arg, "=/"), strings.Contains(arg, `=\`):
		return true
	// The filters that open a file by name.
	case strings.Contains(lower, "movie="):
		return true
	}
	for _, p := range ffmpegProtocolPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

// numericFFmpegArg reports whether an argument is a plain number, so a negative
// value ("-1") is not mistaken for an option.
func numericFFmpegArg(arg string) bool {
	s := strings.TrimPrefix(arg, "-")
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && r != '.' {
			return false
		}
	}
	return true
}

// validateFFmpegArgs reports why args may not be handed to ffmpeg, or nil when
// every one of them carries a setting and nothing else.
func validateFFmpegArgs(args []string) error {
	prevWasOption := false
	for _, a := range args {
		isOption := strings.HasPrefix(a, "-") && a != "-" && !numericFFmpegArg(a)
		switch {
		case isOption && deniedFFmpegOptions[strings.ToLower(a)]:
			return fmt.Errorf("ffmpeg argument %q is not allowed: it would change what ffmpeg reads", a)
		case pathLikeFFmpegArg(a):
			return fmt.Errorf("ffmpeg argument %q names a file or a URL; extra arguments may only carry settings", a)
		case !isOption && !prevWasOption:
			return fmt.Errorf("ffmpeg argument %q would add an input or output file; extra arguments may only carry settings", a)
		}
		prevWasOption = isOption
	}
	return nil
}
