// semanticwal 是独立的关系式 WAL 校验入口，不替代既有六断言。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/goalos/goalos/test/semanticwal"
)

func main() {
	walPath := flag.String("wal", "", "events.jsonl 的显式绝对路径")
	planPath := flag.String("plan", "", "可选：计划 JSON 或归档 ChatResponse 的显式绝对路径")
	flag.Parse()
	if *walPath == "" {
		fmt.Fprintln(os.Stderr, "用法: semanticwal -wal <绝对路径> [-plan <绝对路径>]")
		os.Exit(2)
	}
	evts, err := semanticwal.LoadWAL(*walPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	edges := []semanticwal.Edge{}
	if *planPath != "" {
		edges, err = semanticwal.LoadEdges(*planPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	report := semanticwal.Validate(evts, edges)
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if !report.Passed() {
		os.Exit(1)
	}
}
