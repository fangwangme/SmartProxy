package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// serveFrontend serves dashboard files; anything that is not a regular file
// falls back to index.html.
func (s *Server) serveFrontend(writer http.ResponseWriter, request *http.Request) {
	clean := filepath.Clean("/" + request.URL.Path)
	relative := strings.TrimPrefix(clean, "/")
	index := filepath.Join(s.staticDir, "index.html")
	if relative != "" && relative != "." {
		candidate := filepath.Join(s.staticDir, filepath.FromSlash(relative))
		if strings.HasPrefix(candidate, s.staticDir+string(os.PathSeparator)) {
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				http.ServeFile(writer, request, candidate)
				return
			}
		}
	}
	if _, err := os.Stat(index); err != nil {
		http.NotFound(writer, request)
		return
	}
	http.ServeFile(writer, request, index)
}
