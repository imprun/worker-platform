package main

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/imprun/worker-platform/internal/apppackage"
)

type book struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Author string `json:"author"`
}

var catalog = []book{
	{ID: "b-101", Title: "소년이 온다", Author: "한강"},
	{ID: "b-102", Title: "채식주의자", Author: "한강"},
	{ID: "b-103", Title: "1984", Author: "조지 오웰"},
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--check" {
		return
	}
	var request apppackage.Invocation
	var input struct {
		Query string `json:"query"`
	}
	if json.NewDecoder(os.Stdin).Decode(&request) != nil || json.Unmarshal(request.Input, &input) != nil {
		os.Exit(apppackage.InvalidInputExitCode)
	}
	query := strings.ToLower(strings.TrimSpace(input.Query))
	items := make([]book, 0, len(catalog))
	for _, entry := range catalog {
		if strings.Contains(strings.ToLower(entry.Title+" "+entry.Author), query) {
			items = append(items, entry)
		}
	}
	if json.NewEncoder(os.Stdout).Encode(struct {
		Items []book `json:"items"`
		Total int    `json:"total"`
	}{Items: items, Total: len(items)}) != nil {
		os.Exit(1)
	}
}
