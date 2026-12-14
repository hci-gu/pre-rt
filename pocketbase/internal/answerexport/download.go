package answerexport

import (
	"archive/zip"
	"bytes"
	"context"
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

//go:embed writer.py
var writer string

//go:embed dictionary.json
var dictionary []byte

type form struct {
	ID, Name, CSV string
	Keys          []string
	Dependency    []string
	Condition     any
	// The old checkbox CSV cannot distinguish a selected zero from an unselected
	// option, or represent a retired option. Supply the original selections too.
	Checkboxes map[string]map[string]any
	// Keep typed nulls and historical structured answers alongside their legacy CSV display.
	Originals map[string]map[string]any
}
type schema struct {
	Exported  string
	Forms     []form
	Questions map[string]QuestionInfo
}

func Download(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	if _, err := e.App.FindRecordById("exports", id); err != nil {
		return apis.NewNotFoundError("Export not found", nil)
	}
	dir, err := os.MkdirTemp("", "study-export-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "data_export.zip")
	if err := build(e.Request.Context(), e.App, path); err != nil {
		return apis.NewInternalServerError("Could not generate study export. The download link can be retried.", err)
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	// Re-check and claim in one transaction so concurrent downloads cannot
	// both consume the same link. A writer failure leaves the link retryable.
	if err := e.App.RunInTransaction(func(tx core.App) error {
		rec, err := tx.FindRecordById("exports", id)
		if err != nil {
			return apis.NewNotFoundError("Export not found", nil)
		}
		return tx.Delete(rec)
	}); err != nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Response.Header().Set("Content-Disposition", `attachment; filename="data_export.zip"`)
	e.Response.Header().Set("Content-Type", "application/zip")
	_, err = io.Copy(e.Response, file)
	return err
}

func build(ctx context.Context, app core.App, path string) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	z := zip.NewWriter(file)
	s := schema{Exported: time.Now().UTC().Format(time.RFC3339), Questions: map[string]QuestionInfo{}}
	// Materialise the records in one transaction, then release the database
	// before compressing files or starting the SAV writer.
	tables := map[string][]*core.Record{}
	err = app.RunInTransaction(func(tx core.App) error {
		for _, name := range []string{"users", "questionOptions", "questions", "questionnaires", "answers"} {
			records, err := tx.FindRecordsByFilter(name, "", "id", 0, 0)
			if err != nil {
				return err
			}
			tables[name] = records
		}
		return nil
	})
	if err == nil {
		err = writeSnapshot(tables, z, &s)
	}
	if closeErr := z.Close(); err == nil {
		err = closeErr
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	python := os.Getenv("SPSS_PYTHON")
	if python == "" {
		python = "python3"
	}
	cmd := exec.CommandContext(ctx, python, "-c", writer, path)
	// Keep study data out of command arguments and logs.
	payload, err := json.Marshal(struct {
		Schema     schema
		Dictionary json.RawMessage
	}{s, dictionary})
	if err != nil {
		return err
	}
	cmd.Stdin = bytes.NewReader(payload)
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("SPSS export writer failed (check SPSS_PYTHON and installed requirements): %w", err)
	}
	return nil
}

func csvFile(z *zip.Writer, name string, header []string, rows [][]string) error {
	f, err := z.Create(name)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	if err = w.Write(header); err != nil {
		return err
	}
	return w.WriteAll(rows)
}

func writeSnapshot(tables map[string][]*core.Record, z *zip.Writer, s *schema) error {
	users := tables["users"]
	if err := WriteParticipants(z, users); err != nil {
		return err
	}
	options := tables["questionOptions"]
	sets := map[string]*core.Record{}
	for _, r := range options {
		sets[r.Id] = r
	}
	questions := tables["questions"]
	for _, r := range questions {
		q := QuestionInfo{Name: stripHTML(r.GetString("text")), Type: r.GetString("type"), Dependency: r.GetString("dependency"), OptionSet: r.GetString("options"), Condition: r.Get("dependencyValue")}
		if o := sets[q.OptionSet]; o != nil {
			q.Options = o.GetStringSlice("value")
			q.Followup = o.GetStringSlice("followup")
		}
		s.Questions[r.Id] = q
	}
	forms := tables["questionnaires"]
	byID := map[string]*core.Record{}
	names := map[string]string{}
	groups := map[string][]*core.Record{}
	for _, r := range forms {
		byID[r.Id] = r
		names[r.Id] = r.GetString("name")
		groups[r.Id] = nil
	}
	participantCodes := make(map[string]string, len(users))
	for _, user := range users {
		participantCodes[user.Id] = user.GetString("code")
	}
	for _, r := range tables["answers"] {
		if _, linked := participantCodes[r.GetString("user")]; !linked {
			continue
		}
		id := r.GetString("questionnaire")
		if id == "" {
			id = "unknown"
		}
		groups[id] = append(groups[id], r)
	}
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	used := map[string]bool{}
	for _, id := range ids {
		rows := groups[id]
		f := form{ID: id, Name: names[id], Checkboxes: map[string]map[string]any{}, Originals: map[string]map[string]any{}}
		if r := byID[id]; r != nil {
			f.Keys = r.GetStringSlice("questions")
			f.Dependency = r.GetStringSlice("dependency")
			f.Condition = r.Get("dependencyValue")
		}
		f.Keys = QuestionKeys(f.Keys, rows)
		for _, key := range f.Keys {
			s.Questions[key] = ResolveInfo(key, s.Questions, names)
		}
		if len(rows) > 0 {
			base := strings.ReplaceAll(strings.ToLower(f.Name), " ", "_")
			if base == "" || strings.ContainsAny(base, "/\\") || used[base] {
				base = id
			}
			for used[base] {
				base += "_" + id
			}
			used[base] = true
			f.CSV = base + "_ids.csv"
			if err := writeForm(z, &f, rows, s.Questions, participantCodes, base); err != nil {
				return err
			}
		}
		s.Forms = append(s.Forms, f)
	}
	keys := make([]string, 0, len(s.Questions))
	for k := range s.Questions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lookup := make([][]string, 0, len(keys))
	for _, key := range keys {
		lookup = append(lookup, []string{key, s.Questions[key].Name})
	}
	return csvFile(z, "question_lookup.csv", []string{"question_id", "question_name"}, lookup)
}

var placeholder = regexp.MustCompile(`\{\w+\}`)
var amount = regexp.MustCompile(`\{(\d+)\}`)

func writeForm(z *zip.Writer, f *form, records []*core.Record, questions map[string]QuestionInfo, participantCodes map[string]string, base string) error {
	meta := []string{"id", "user", "code", "started", "date", "created", "updated"}
	ids := append([]string{}, meta...)
	labels := append([]string{}, meta...)
	for _, key := range f.Keys {
		q := questions[key]
		if q.Type == "multipleChoice" && len(q.Options) > 0 {
			for _, opt := range q.Options {
				ids = append(ids, key+"_"+opt)
				labels = append(labels, q.Name+" - "+opt)
			}
		} else {
			ids = append(ids, key)
			labels = append(labels, q.Name)
		}
	}
	var rows [][]string
	for _, r := range records {
		var answers map[string]any
		if err := json.Unmarshal([]byte(r.GetString("answers")), &answers); err != nil {
			return fmt.Errorf("invalid stored answer JSON: %w", err)
		}
		row := make([]string, 0, len(ids))
		for _, field := range meta {
			if field == "code" {
				row = append(row, participantCodes[r.GetString("user")])
			} else {
				row = append(row, r.GetString(field))
			}
		}
		for _, key := range f.Keys {
			q := questions[key]
			v := answers[key]
			if q.Type != "multipleChoice" || len(q.Options) == 0 {
				val := ""
				if _, exists := answers[key]; exists {
					val = fmt.Sprint(v)
					switch v.(type) {
					case nil, map[string]any, []any:
						if f.Originals[r.Id] == nil {
							f.Originals[r.Id] = map[string]any{}
						}
						f.Originals[r.Id][key] = v
					}
				}
				row = append(row, val)
				continue
			}
			if MissingAnswer(v) {
				row = append(row, make([]string, len(q.Options))...)
				continue
			}
			if f.Checkboxes[r.Id] == nil {
				f.Checkboxes[r.Id] = map[string]any{}
			}
			f.Checkboxes[r.Id][key] = v
			selected, ok := v.([]any)
			if !ok {
				selected = []any{v}
			}
			for _, opt := range q.Options {
				value := "0"
				for _, ans := range selected {
					raw := fmt.Sprint(ans)
					if placeholder.ReplaceAllString(raw, "{}") != placeholder.ReplaceAllString(opt, "{}") {
						continue
					}
					if strings.Contains(opt, "{AMOUNT}") {
						if m := amount.FindStringSubmatch(raw); m != nil {
							value = m[1]
						}
					} else {
						value = "1"
					}
					break
				}
				row = append(row, value)
			}
		}
		rows = append(rows, row)
	}
	if err := csvFile(z, f.CSV, ids, rows); err != nil {
		return err
	}
	return csvFile(z, base+"_names.csv", UniqueHeaders(labels, ids), rows)
}
