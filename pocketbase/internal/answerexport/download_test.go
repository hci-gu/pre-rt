package answerexport

import (
	"archive/zip"
	"bytes"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	_ "github.com/pocketbase/pocketbase/migrations"
	"myapp/internal/testquestionnaires"
	_ "myapp/migrations"
)

// Uses the same Python environment as a local export. Set SPSS_PYTHON to run
// this integration check on machines without the writer in the default Python.
func TestFullDownload(t *testing.T) {
	python := os.Getenv("SPSS_PYTHON")
	if python == "" {
		python = "python3"
		if exec.Command(python, "-c", "import pyreadstat, pandas").Run() != nil {
			t.Skip("install SPSS writer requirements for round-trip test")
		}
	}
	app := core.NewBaseApp(core.BaseAppConfig{DataDir: t.TempDir()})
	if err := app.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	defer app.ResetBootstrapState()
	if err := app.RunAllMigrations(); err != nil {
		t.Fatal(err)
	}
	for _, filename := range []string{"production-20261007.json", "follow-up-3-months.json"} {
		raw, err := os.ReadFile(filepath.Join("../../../content/questionnaires", filename))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = testquestionnaires.Prepare(app, raw); err != nil {
			t.Fatal(err)
		}
	}
	newRecord := func(table string) *core.Record {
		c, err := app.FindCollectionByNameOrId(table)
		if err != nil {
			t.Fatal(err)
		}
		r := core.NewRecord(c)
		r.Id = core.GenerateDefaultRandomId()
		return r
	}
	save := func(r *core.Record) {
		t.Helper()
		if err := app.SaveNoValidate(r); err != nil {
			t.Fatal(err)
		}
	}
	user := newRecord("users")
	user.Set("code", "001")
	save(user)
	nonreporter := newRecord("users")
	nonreporter.Set("code", "002")
	nonreporter.Set("phoneNumber", "audit-secondary")
	save(nonreporter)
	forms, err := app.FindAllRecords("questionnaires")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range forms {
		answers := map[string]any{}
		switch f.Id {
		case "sdzkpd49ndccf5b":
			answers = map[string]any{"lf5ya5abfuyb5uo": "Ja", "1ztexj9r49nliqc": "10cm", "xxye1so1puvkwqd": "Rad ett\nÅäö", "historical": "gammal"}
		case "u6917wm639q1d01":
			answers = map[string]any{"iusye568rmxlfoj": []string{"Ja, jag har fött {0} barn vaginalt", "Retired choice"}, "followup_5u3cydwh92re50o_i235kaza3489msm": "2 - Måttligt", "w60agvus8oz07k8_fjkqkrffjmulav7_1": "Vid upprepade tillfällen"}
		}
		r := newRecord("answers")
		r.Set("answers", answers)
		r.Set("user", user.Id)
		r.Set("questionnaire", f.Id)
		r.Set("date", "2026-03-29 00:00:00.000Z")
		save(r)
	}
	for _, missingUser := range []string{"", "deletedaccount1"} {
		orphan := newRecord("answers")
		orphan.Set("user", missingUser)
		orphan.Set("questionnaire", "sdzkpd49ndccf5b")
		orphan.Set("answers", map[string]any{"excluded_only_key": "excluded answer"})
		save(orphan)
	}
	link := newRecord("exports")
	save(link)
	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	router.GET("/data-export/{id}", Download)
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/data-export/"+link.Id, nil))
		return w
	}
	t.Setenv("SPSS_PYTHON", filepath.Join(t.TempDir(), "missing"))
	if w := get(); w.Code != 500 {
		t.Fatalf("writer failure returned %d %s", w.Code, w.Body.String())
	}
	t.Setenv("SPSS_PYTHON", python)
	response := get()
	if response.Code != 200 {
		t.Fatalf("retry status %d: %s", response.Code, response.Body.String())
	}
	if count, err := app.CountRecords("answers"); err != nil || count != int64(len(forms)+2) {
		t.Fatalf("export changed stored answers: count=%d, err=%v", count, err)
	}
	if got := get().Code; got != 404 {
		t.Fatalf("reused link returned %d", got)
	}
	data := response.Body.Bytes()
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"participants", "baseline", "daily", "initial", "followup_3m", "test_form", "treatment_end", "pcl5"} {
		if _, err = z.Open("spss/" + name + ".sav"); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(t.TempDir(), "download.zip")
	if err = os.WriteFile(archive, data, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "verify_download_test.py", archive)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("round-trip failed: %v\n%s", err, output)
	}
}
