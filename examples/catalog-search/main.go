package main

import (
	"encoding/json"
	"io"
	"os"
	"strings"
)

const invalidInputExitCode = 2

type book struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Author string `json:"author"`
}

var catalog = []book{
	{ID: "catalog-101", Title: "달빛 도서관", Author: "Mina Park"},
	{ID: "catalog-102", Title: "별빛 지도", Author: "Hana Lee"},
	{ID: "catalog-103", Title: "바람 정원", Author: "Mina Park"},
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout))
}

func run(args []string, stdin io.Reader, stdout io.Writer) int {
	if len(args) == 1 && args[0] == "--check" {
		return 0
	}
	if len(args) != 0 {
		return invalidInputExitCode
	}

	var request struct {
		Input struct {
			Query string `json:"query"`
		} `json:"input"`
	}
	if err := json.NewDecoder(stdin).Decode(&request); err != nil {
		return invalidInputExitCode
	}
	query := strings.ToLower(strings.TrimSpace(request.Input.Query))
	if query == "" {
		return invalidInputExitCode
	}

	items := make([]book, 0)
	for _, entry := range catalog {
		if strings.Contains(strings.ToLower(entry.Title), query) || strings.Contains(strings.ToLower(entry.Author), query) {
			items = append(items, entry)
		}
	}
	response := struct {
		Items []book `json:"items"`
		Total int    `json:"total"`
	}{Items: items, Total: len(items)}
	if err := json.NewEncoder(stdout).Encode(response); err != nil {
		return 1
	}
	return 0
}
