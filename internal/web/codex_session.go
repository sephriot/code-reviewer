package web

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/sephriot/code-reviewer/internal/db"
)

type codexUsage struct {
	Model    string
	Duration time.Duration
	Tokens   string
}

var codexThreadID = regexp.MustCompile("^[a-fA-F0-9-]{36}$")

func reviewUsage(r db.Review) *codexUsage {
	if !codexThreadID.MatchString(r.CodexThreadID) {
		return nil
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		home = filepath.Join(dir, ".codex")
	}
	sessions := os.DirFS(filepath.Join(home, "sessions"))
	day := r.CreatedAt.Local()
	for _, date := range []time.Time{day, day.AddDate(0, 0, -1)} {
		paths, _ := fs.Glob(sessions, date.Format("2006/01/02")+"/rollout-*-"+r.CodexThreadID+".jsonl")
		if len(paths) == 1 {
			file, err := sessions.Open(paths[0])
			if err != nil {
				return nil
			}
			defer file.Close()
			return firstTurnUsage(json.NewDecoder(file))
		}
	}
	return nil
}

func firstTurnUsage(dec *json.Decoder) *codexUsage {
	var usage codexUsage
	for {
		var event struct {
			Type    string `json:"type"`
			Payload struct {
				Type       string `json:"type"`
				Model      string `json:"model"`
				DurationMS int64  `json:"duration_ms"`
				Info       struct {
					Total struct {
						Tokens int64 `json:"total_tokens"`
					} `json:"total_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if err := dec.Decode(&event); err != nil {
			return nil
		}
		p := event.Payload
		switch event.Type {
		case "turn_context":
			usage.Model = p.Model
		case "event_msg":
			switch p.Type {
			case "token_count":
				if p.Info.Total.Tokens > 0 {
					usage.Tokens = humanize.Comma(p.Info.Total.Tokens)
				}
			case "task_complete":
				usage.Duration = (time.Duration(p.DurationMS) * time.Millisecond).Round(time.Second)
				return &usage
			}
		}
	}
}
