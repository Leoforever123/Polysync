package webui

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed static/*
var files embed.FS

func Handler() http.Handler {
	static, _ := fs.Sub(files, "static")
	etags := make(map[string]string)
	_ = fs.WalkDir(static, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if data, readErr := fs.ReadFile(static, path); readErr == nil {
			sum := sha256.Sum256(data)
			etags["/"+path] = `"` + hex.EncodeToString(sum[:12]) + `"`
		}
		return nil
	})
	if rootTag, ok := etags["/index.html"]; ok {
		etags["/"] = rootTag
	}
	fileServer := http.FileServer(http.FS(static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if tag, ok := etags[r.URL.Path]; ok {
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("ETag", tag)
				if etagMatches(r.Header.Get("If-None-Match"), tag) {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}

func etagMatches(header, target string) bool {
	if header == "" {
		return false
	}
	for part := range strings.SplitSeq(header, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == "*" || candidate == target || strings.TrimPrefix(candidate, "W/") == target {
			return true
		}
	}
	return false
}
