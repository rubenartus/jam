package app

import (
	"net/http"

	"jam/internal/gitx"
)

func httpClient() *http.Client { return &http.Client{} }

func loadRunningAt(dir string) (Running, bool) {
	r, err := gitx.Open(dir)
	if err != nil {
		return Running{}, false
	}
	return loadRunning(r)
}
