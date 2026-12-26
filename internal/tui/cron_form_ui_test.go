package tui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	kataapi "go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/tui/tuiclient"
	katauid "go.kenn.io/kata/internal/uid"
)

type cronPut struct {
	uid   string
	write kataapi.PutCronJobBody
}

// cronWriteTestAPI doubles the cron write boundary; reads come from the fixture.
type cronWriteTestAPI struct {
	*cronReadTestAPI
	workflowPuts  []workflowPut
	workflowShown db.CronWorkflow
	puts          []cronPut
	putErrs       []error // consumed one per put
	shown         db.CronJob
	showErr       error
	issueUIDs     map[string]string
	archives      []tuiclient.CronArchiveChange
	archiveErr    error
}

func (a *cronWriteTestAPI) ShowCronJob(context.Context, int64, string) (tuiclient.CronJobRead, error) {
	return tuiclient.CronJobRead{Job: a.shown}, a.showErr
}

func (a *cronWriteTestAPI) PutCronJob(_ context.Context, _ int64, uid string, w kataapi.PutCronJobBody) error {
	a.puts = append(a.puts, cronPut{uid, w})
	return a.nextPutError(kataapi.CronJobFrom(a.shown))
}

func (a *cronWriteTestAPI) ArchiveCronDefinition(_ context.Context, _ int64, change tuiclient.CronArchiveChange) error {
	a.archives = append(a.archives, change)
	return a.archiveErr
}

type workflowPut struct {
	uid   string
	write kataapi.PutCronWorkflowBody
}

func (a *cronWriteTestAPI) ShowCronWorkflow(context.Context, int64, string) (db.CronWorkflow, error) {
	return a.workflowShown, a.showErr
}

func (a *cronWriteTestAPI) PutCronWorkflow(_ context.Context, _ int64, uid string, w kataapi.PutCronWorkflowBody) error {
	a.workflowPuts = append(a.workflowPuts, workflowPut{uid, w})
	return a.nextPutError(kataapi.CronWorkflowFrom(a.workflowShown))
}

func (a *cronWriteTestAPI) nextPutError(current any) error {
	if len(a.putErrs) == 0 {
		return nil
	}
	err := a.putErrs[0]
	a.putErrs = a.putErrs[1:]
	var apiErr *tuiclient.APIError
	if errors.As(err, &apiErr) && apiErr.Code == "cron_conflict" {
		raw, marshalErr := json.Marshal(struct {
			Current any `json:"current"`
		}{current})
		if marshalErr != nil {
			return marshalErr
		}
		apiErr.Data = raw
	}
	return err
}

func (a *cronWriteTestAPI) ReadIssue(_ context.Context, _ int64, ref string) (*tuiclient.IssueDetail, error) {
	uid, ok := a.issueUIDs[ref]
	if !ok {
		return nil, &tuiclient.APIError{Status: http.StatusNotFound, Code: "not_found"}
	}
	return &tuiclient.IssueDetail{Issue: &tuiclient.Issue{UID: uid}}, nil
}

func cronWriteFixture(t *testing.T) (Model, *cronWriteTestAPI) {
	t.Helper()
	m := cronFixture(t)
	api := &cronWriteTestAPI{cronReadTestAPI: &cronReadTestAPI{data: *m.cron.data}, issueUIDs: map[string]string{"abc4": cronTestIssue}}
	m.api = api
	m.list.actor = "alice"
	return m, api
}

func ctrlKey(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Mod: tea.ModCtrl} }

// press routes a key to the cron screen and returns the command it produced.
func press(m Model, msg tea.KeyPressMsg) (Model, tea.Cmd) { return m.routeCronKey(msg) }

// settle runs the command and delivers the cron result it returns.
func settle(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	require.NotNil(t, cmd)
	switch msg := cmd().(type) {
	case cronSavedMsg:
		m, _ = m.cronSaved(msg)
	case workflowOpenedMsg:
		m, _ = m.workflowOpened(msg)
	case cronEditOpenedMsg:
		m, _ = m.cronEditOpened(msg)
	default:
		t.Fatalf("unexpected message %T", msg)
	}
	return m
}

func TestCronNewJobKeyIsScopedToJobs(t *testing.T) {
	m, _ := cronWriteFixture(t)
	m, _ = updateModel(m, keyRune('n'))
	require.NotNil(t, m.cron.form)
	require.True(t, katauid.Valid(m.cron.form.uid), "the form mints the job UID")
	require.True(t, m.cron.form.create)
	minted := m.cron.form.uid

	m, _ = updateModel(m, keyRune('q'))
	require.Equal(t, modalNone, m.modal, "keys go to the form, not to the global quit")
	require.Contains(t, stripANSI(m.viewBody()), "New job")
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	require.Equal(t, "q", m.cron.form.val[cfName], "the typed q is in the draft")
	require.Equal(t, minted, m.cron.form.uid)

	runs := sendRune(cronFixture(t), '3')
	runs = sendRune(runs, 'n')
	require.Nil(t, runs.cron.form)
}

func TestCronCreateResendKeepsUID(t *testing.T) {
	m, api := cronWriteFixture(t)
	m, _ = press(m, keyRune('n'))
	f := m.cron.form
	f.val[cfName], f.val[cfParent], f.val[cfTitle] = "Weekly report", "abc4", "Report"
	f.validate()
	api.putErrs = []error{errors.New("connection reset"), nil}

	m, cmd := press(m, ctrlKey('o'))
	require.True(t, m.cron.form.saving)
	m, ignored := press(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	require.Nil(t, ignored)
	require.NotNil(t, m.cron.form)
	m = settle(t, m, cmd)
	require.NotNil(t, m.cron.form, "a failed save keeps the draft")
	require.Contains(t, m.cron.form.general, "connection reset")

	m, cmd = press(m, ctrlKey('o'))
	m = settle(t, m, cmd)
	require.Nil(t, m.cron.form)
	require.Len(t, api.puts, 2)
	require.Equal(t, api.puts[0].uid, api.puts[1].uid, "resending a create is the same create")
	require.Empty(t, api.puts[1].write.ExpectedEventUID)
	require.Equal(t, cronTestIssue, api.puts[1].write.Definition.Issue.ParentUID, "the parent ref is resolved to its UID")
	require.Equal(t, "alice", api.puts[1].write.Actor)
	require.Equal(t, "Created Weekly report", m.toast.text)
}

func TestCronCtrlSSavesEditedJob(t *testing.T) {
	env := testenv.New(t)
	c := tuiclient.NewClient(env.URL, env.HTTP)
	project, err := c.EnsureProject(t.Context(), "cron-save-example", "alice")
	require.NoError(t, err)
	rec := executeRecord(`{}`)
	require.NoError(t, c.PutCronJob(t.Context(), project.ID, rec.UID, kataapi.PutCronJobBody{Name: "Original", Actor: "alice", Definition: kataapi.CronJobDefinitionFrom(rec.Definition)}))
	stale := rec.Definition
	stale.Trigger = cron.Trigger{Kind: "cron", Cron: "0 0 30 2 *"}
	raw, err := json.Marshal(stale)
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE cron_jobs SET definition_json=? WHERE uid=?`, string(raw), rec.UID)
	require.NoError(t, err)
	read, err := c.ShowCronJob(t.Context(), project.ID, rec.UID)
	require.NoError(t, err)
	rec = read.Job
	m := cronFixture(t)
	m.api, m.scope.projectID, m.list.actor = c, project.ID, "alice"
	m.cron.form, err = cronFormFor(rec, nil)
	require.NoError(t, err)
	require.Contains(t, stripANSI(m.viewBody()), "never fires")
	m, refused := press(m, ctrlKey('s'))
	require.Nil(t, refused)
	unchanged, err := c.ShowCronJob(t.Context(), project.ID, rec.UID)
	require.NoError(t, err)
	require.Equal(t, rec.DefinitionEventUID, unchanged.Job.DefinitionEventUID)
	m.cron.form.val[cfCron] = "0 0 28 2 *"
	m.cron.form.val[cfName] = "Renamed"
	m, cmd := press(m, ctrlKey('s'))
	if cmd != nil {
		m = settle(t, m, cmd)
	}
	saved, err := c.ShowCronJob(t.Context(), project.ID, rec.UID)
	require.NoError(t, err)
	require.Equal(t, "Renamed", saved.Job.Name)
	require.NotEqual(t, rec.DefinitionEventUID, saved.Job.DefinitionEventUID)
	require.Equal(t, "0 0 28 2 *", saved.Job.Definition.Trigger.Cron)
	require.Nil(t, m.cron.form)
}

func TestCronFormFieldTraversalSkipsLockedParent(t *testing.T) {
	for _, key := range []tea.KeyPressMsg{
		{Code: tea.KeyTab}, {Code: tea.KeyTab, Mod: tea.ModShift}, {Code: tea.KeyEnter},
	} {
		t.Run(key.String(), func(t *testing.T) {
			m, _ := openEdit(t, nativeRecord())
			from, want := cfZone, cfTitle
			if key.Mod == tea.ModShift {
				from, want = cfTitle, cfZone
			}
			m.cron.form.focusField(from)
			m, _ = press(m, key)
			require.Equal(t, want, m.cron.form.focus)
		})
	}
}

func TestCronSaveNamesUnknownIssueBesideField(t *testing.T) {
	m, api := cronWriteFixture(t)
	m, _ = press(m, keyRune('n'))
	m.cron.form.val[cfName], m.cron.form.val[cfParent], m.cron.form.val[cfTitle] = "Weekly", "zzzz", "Report"
	m, cmd := press(m, ctrlKey('o'))
	m = settle(t, m, cmd)
	require.Empty(t, api.puts)
	require.Equal(t, cfParent, m.cron.form.err.field)
	require.Contains(t, m.cron.form.err.text, "no issue")
}

func TestCronEditConflictKeepsDraftAndAppliesToCurrent(t *testing.T) {
	m, api := openEdit(t, executeRecord(`{"keep":1}`))
	require.NotNil(t, m.cron.form)
	require.False(t, m.cron.form.create)
	opened := api.shown.DefinitionEventUID

	m.cron.form.val[cfTitle] = "My edit"
	api.shown.DefinitionEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB8"
	api.shown.Definition.Enabled = false
	api.shown.Definition.Trigger = cron.Trigger{Kind: "cron", Cron: "0 0 30 2 *"}
	api.showErr = errors.New("current job must come from the conflict response")
	api.putErrs = []error{&tuiclient.APIError{Status: http.StatusConflict, Code: "cron_conflict"}, nil}

	m, cmd := press(m, ctrlKey('o'))
	m = settle(t, m, cmd)
	require.Equal(t, opened, api.puts[0].write.ExpectedEventUID, "the edit is guarded on the event it read")
	require.NotNil(t, m.cron.form.conflict)
	require.Equal(t, "My edit", m.cron.form.val[cfTitle], "the draft survives the conflict")
	view := stripANSI(m.viewBody())
	require.Contains(t, view, "01ARZ3NDEKTSV4RRFFQ69G5FB8", "the current job is shown")
	require.Contains(t, view, "save my draft")

	m, cmd = press(m, ctrlKey('o'))
	m = settle(t, m, cmd)
	require.Nil(t, m.cron.form)
	require.Len(t, api.puts, 2)
	require.Equal(t, "01ARZ3NDEKTSV4RRFFQ69G5FB8", api.puts[1].write.ExpectedEventUID, "the draft is applied to the current definition")
	require.Equal(t, "My edit", api.puts[1].write.Definition.Issue.Title)
	require.True(t, api.puts[1].write.Definition.Enabled, "saving replaces the whole definition with the kept draft")
}

func TestCronConflictRefusesFutureVersion(t *testing.T) {
	m, api := openEdit(t, executeRecord(`{}`))
	m.cron.form.val[cfTitle] = "My draft"
	opened := m.cron.form.expected
	api.shown.Definition.Version = 2
	api.shown.DefinitionEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB8"
	api.putErrs = []error{&tuiclient.APIError{Status: http.StatusConflict, Code: "cron_conflict"}}
	m, cmd := press(m, ctrlKey('o'))
	m = settle(t, m, cmd)
	require.NotNil(t, m.cron.form)
	require.Nil(t, m.cron.form.conflict, "an unsupported definition cannot authorize replacement")
	require.Contains(t, m.cron.form.general, "version")
	require.Equal(t, "My draft", m.cron.form.val[cfTitle])
	require.Equal(t, opened, m.cron.form.expected)
	require.Len(t, api.puts, 1)
}

func TestCronJobKeysRespectMutationAuthority(t *testing.T) {
	for _, tab := range []rune{'2', '4'} {
		for _, key := range []rune{'n', 'e'} {
			for _, pending := range []bool{false, true} {
				m, _ := cronWriteFixture(t)
				m = sendRune(m, tab)
				m.issueScoped, m.scopedWritable = !pending, true
				m.authCapabilitiesRequired, m.authCapabilitiesReady = pending, false
				m, cmd := updateModel(m, keyRune(key))
				require.Nil(t, m.cron.form, "key=%c pending=%v", key, pending)
				require.Equal(t, pending, cmd != nil, "key=%c pending=%v: only pending discovery is retried", key, pending)
			}
		}
	}
}

func openEdit(t *testing.T, record db.CronJob) (Model, *cronWriteTestAPI) {
	t.Helper()
	m, api := cronWriteFixture(t)
	api.shown = record
	api.shown.UID = m.cron.data.jobs[0].UID
	m, cmd := press(m, keyRune('e'))
	return settle(t, m, cmd), api
}

func TestCronEscAsksBeforeDiscardingADirtyDraft(t *testing.T) {
	m, _ := cronWriteFixture(t)
	m, _ = press(m, keyRune('n'))
	m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	require.Nil(t, m.cron.form, "an untouched form closes at once")

	m, _ = press(m, keyRune('n'))
	m, _ = updateModel(m, keyRune('x'))
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	require.NotNil(t, m.cron.form)
	require.Equal(t, modalDiscardCronJob, m.modal)
	require.Contains(t, stripANSI(m.View().Content), "Discard draft?")
	require.Contains(t, stripANSI(m.View().Content), "Your unsaved changes will be lost.")
	m, _ = updateModel(m, keyRune('n'))
	require.NotNil(t, m.cron.form, "n keeps editing")
	require.Equal(t, modalNone, m.modal)
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	m, _ = updateModel(m, keyRune('y'))
	require.Nil(t, m.cron.form)
}

func TestCronEditDefinitionRoundTripsThroughDaemon(t *testing.T) {
	env := testenv.New(t)
	c := tuiclient.NewClient(env.URL, env.HTTP)
	project, err := c.EnsureProject(t.Context(), "cron-ui-example", "alice")
	require.NoError(t, err)
	const options = `{"future":{"keep":[1,2]},"big":12345678901234567890123,"exact":1.10}`
	const jobUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	def := manualExecuteJob(options)
	def.Action.Prompt = "Line one\nLine two"
	err = c.PutCronJob(t.Context(), project.ID, jobUID, kataapi.PutCronJobBody{Name: "Digest", Actor: "alice", Definition: kataapi.CronJobDefinitionFrom(def)})
	require.NoError(t, err)

	m := newTestModel()
	m.width, m.height = 100, 30
	m.scope = scope{projectID: project.ID}
	m.api = c
	m.list.actor = "alice"
	m = sendRune(m, '2')
	list, err := c.ListCronJobs(t.Context(), project.ID, false)
	require.NoError(t, err)
	m, _ = updateModel(m, cronLoadedMsg(cronData{conn: m.connGen, scope: m.scopeGen, jobs: list.Jobs}))

	m, cmd := press(m, keyRune('e'))
	m = settle(t, m, cmd)
	require.NotNil(t, m.cron.form)
	m.cron.form.val[cfTitle] = "Digest of the day"
	m, cmd = press(m, ctrlKey('o'))
	m = settle(t, m, cmd)
	require.Nil(t, m.cron.form)

	read, err := c.ShowCronJob(t.Context(), project.ID, jobUID)
	require.NoError(t, err)
	after := read.Job
	require.Equal(t, "Digest of the day", after.Definition.Issue.Title)
	require.JSONEq(t, options, string(after.Definition.Options))
	require.Contains(t, string(after.Definition.Options), "12345678901234567890123")
	require.Contains(t, string(after.Definition.Options), "1.10")
	require.Equal(t, "Line one\nLine two", after.Definition.Action.Prompt)
}

func TestCronEditRefusesAnArchivedRecord(t *testing.T) {
	m, api := cronWriteFixture(t)
	api.shown = executeRecord(`{}`)
	api.shown.UID = m.cron.data.jobs[0].UID
	api.shown.DeletedAt = new(time.Now())
	m, cmd := press(m, keyRune('e'))
	m = settle(t, m, cmd)
	require.Nil(t, m.cron.form, "saving an archived job's revision would restore it")
	require.Contains(t, m.toast.text, "restore")
}

func TestCronEditResponseNeedsItsContext(t *testing.T) {
	for name, away := range map[string]func(Model) Model{
		"help":          func(m Model) Model { m, _ = updateModel(m, keyRune('?')); return m },
		"other tab":     func(m Model) Model { return sendRune(m, '3') },
		"connection":    func(m Model) Model { m.connGen++; return m },
		"scope":         func(m Model) Model { m.scopeGen++; return m },
		"edit sequence": func(m Model) Model { m.cron.editSeq++; return m },
		"filtering": func(m Model) Model {
			m, _ = press(m, keyRune('/'))
			require.True(t, m.cron.filtering)
			return m
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, api := cronWriteFixture(t)
			api.shown = executeRecord(`{}`)
			api.shown.UID = m.cron.data.jobs[0].UID
			m, cmd := press(m, keyRune('e'))
			m = away(m)
			m = settle(t, m, cmd)
			require.Nil(t, m.cron.form)
		})
	}
}

func TestCronFormTakesPaste(t *testing.T) {
	m, _ := cronWriteFixture(t)
	m, _ = updateModel(m, keyRune('n'))
	m, _ = updateModel(m, tea.PasteMsg{Content: "pasted name"})
	require.Equal(t, "pasted name", m.cron.form.ed.activeField().value())
	require.True(t, m.cron.form.dirty())
	require.Equal(t, "pasted name", m.cron.form.val[cfName])

	m.cron.form.focusField(cfKind) // a choice field takes no text
	m, _ = updateModel(m, tea.PasteMsg{Content: "zzz"})
	require.Equal(t, "pasted name", m.cron.form.val[cfName])
	require.Equal(t, "recurring", m.cron.form.kind)
}

func TestCronEditShowsTheReasonWhenTheJobCannotBeRead(t *testing.T) {
	m, api := cronWriteFixture(t)
	api.showErr = &tuiclient.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "cron not found"}
	m, cmd := press(m, keyRune('e'))
	m = settle(t, m, cmd)
	require.Nil(t, m.cron.form)
	require.Contains(t, m.toast.text, "Could not open the job")
}

func TestCronLongFieldKeepsCursorVisible(t *testing.T) {
	m, _ := openEdit(t, executeRecord(`{}`))
	m.width = 60
	m.cron.form.val[cfName] = strings.Repeat("x", 100)
	m.cron.form.focusField(cfName)
	m, _ = updateModel(m, tea.PasteMsg{Content: "TAILMARK"})
	require.Contains(t, stripANSI(m.viewBody()), "TAILMARK")
}

func TestCronScopeResetClosesDiscardModal(t *testing.T) {
	m, _ := openEdit(t, executeRecord(`{}`))
	m.cron.form.val[cfTitle] = "changed"
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	require.Equal(t, modalDiscardCronJob, m.modal)
	m.scopeGen++
	m, _ = m.cronSync()
	require.Equal(t, modalNone, m.modal)
}

func TestCronConflictShowsCurrentDefinition(t *testing.T) {
	m, api := openEdit(t, executeRecord(`{}`))
	m.cron.form.val[cfTitle] = "My draft"
	api.shown.Name = "Current name"
	api.shown.DefinitionEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB8"
	api.shown.Definition.Action.Prompt = "Current prompt"
	api.shown.Definition.Options = []byte(`{"current_option":12345678901234567890}`)
	api.putErrs = []error{&tuiclient.APIError{Status: http.StatusConflict, Code: "cron_conflict"}}
	m, cmd := press(m, ctrlKey('o'))
	m = settle(t, m, cmd)
	require.Equal(t, "My draft", m.cron.form.val[cfTitle])
	var viewed strings.Builder
	for range 60 {
		viewed.WriteString(stripANSI(m.viewBody()))
		m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	require.Contains(t, viewed.String(), "Current prompt")
	require.Contains(t, viewed.String(), "12345678901234567890")
}

func TestCronTextFieldsUseExternalEditorWithoutChangingStoredText(t *testing.T) {
	rec := executeRecord(`{}`)
	rec.Definition.Issue.Title = " Title "
	f, err := cronFormFor(rec, nil)
	require.NoError(t, err)
	f.val[cfName] = "Renamed"
	_, def, err := f.build(cronUIDResolver(nil))
	require.NoError(t, err)
	require.Equal(t, " Title ", def.Issue.Title)

	t.Setenv("TMPDIR", t.TempDir())
	for _, field := range []cronField{cfBody, cfPrompt, cfMessage, cfOptions} {
		t.Run(cronFieldLabels[field], func(t *testing.T) {
			rec := executeRecord(" {\n\t\"exact\": 1.10\r\n} ")
			original := "make:\r\n\tgo test ./...\n"
			if field == cfBody || field == cfPrompt {
				original += strings.Repeat("x\n", 10005)
			}
			rec.Definition.Issue.Body, rec.Definition.Action.Prompt = original, original
			if field == cfMessage {
				rec.Definition.Action = cron.Action{Kind: "notify", Recipient: "alice", Message: original}
				rec.Definition.Issue = &cron.IssuePolicy{Kind: "existing", UID: cronTestIssue}
			}
			if field == cfOptions {
				original = string(rec.Definition.Options)
			}
			m, _ := openEdit(t, rec)
			m.cron.form.focusField(field)
			require.Equal(t, original, m.cron.form.val[field])
			m, cmd := updateModel(m, ctrlKey('e'))
			require.NotNil(t, cmd, "long text uses the existing editor handoff")
			// The editor return carries exact bytes, including content beyond the textarea's limits.
			edited := original + strings.Repeat("x\n", 10005)
			switch field {
			case cfMessage:
				edited = original + "changed\n"
			case cfOptions:
				edited = " {\n\t\"exact\": 1.10,\r\n\"more\": true\n} "
			}
			m, _ = updateModel(m, editorReturnedMsg{formGen: m.nextFormGen, content: edited})
			require.Equal(t, edited, m.cron.form.val[field])
			_, def, err := m.cron.form.build(cronUIDResolver(nil))
			require.NoError(t, err)
			got := def.Action.Prompt
			switch field {
			case cfBody:
				got = def.Issue.Body
			case cfMessage:
				got = def.Action.Message
			case cfOptions:
				got = string(def.Options)
			}
			require.Equal(t, edited, got)
		})
	}
}

func TestCronNativeCreateRefreshesParentActivity(t *testing.T) {
	useInstantTicks(t)
	env := testenv.New(t)
	c := tuiclient.NewClient(env.URL, env.HTTP)
	project, err := c.EnsureProject(t.Context(), "cron-parent-example", "alice")
	require.NoError(t, err)
	parent, err := c.CreateIssue(t.Context(), project.ID, tuiclient.CreateIssueBody{Title: "Parent", Actor: "alice"})
	require.NoError(t, err)
	m := newTestModel()
	m.api, m.scope, m.list.actor = c, scope{projectID: project.ID}, "alice"
	m.detail.scopePID = project.ID
	m.detail.issue = parent.Issue
	for _, msg := range runCmdTree(m.detail.refetch(c)) {
		m.detail, _ = m.detail.Update(msg, m.keymap, c)
	}
	before := len(m.detail.events)
	f := newNativeForm(t)
	f.val[cfParent] = parent.Issue.UID
	m.cron.form = f
	msg := m.cronSaveCmd(*f)().(cronSavedMsg)
	require.NoError(t, msg.err)
	m, cmd := m.cronSaved(msg)
	for _, msg := range runCmdTree(cmd) {
		m.detail, _ = m.detail.Update(msg, m.keymap, c)
	}
	require.Greater(t, len(m.detail.events), before)

	// Resend the retained draft after the daemon committed the first send.
	m.cron.form = f
	m = settle(t, m, m.cronSaveCmd(*f))
	require.NotNil(t, m.cron.form)
	require.NotNil(t, m.cron.form.conflict)
	require.Equal(t, f.uid, m.cron.form.conflict.UID)
	list, err := c.ListCronJobs(t.Context(), project.ID, false)
	require.NoError(t, err)
	jobs := list.Jobs
	require.Len(t, jobs, 1)
	require.Equal(t, f.uid, jobs[0].UID)
}

func TestCronValidationMessagesRemainVisible(t *testing.T) {
	for _, tc := range []struct {
		name, expression string
		width, height    int
		long             bool
	}{
		{"short", "invalid", 60, 24, false},
		{"descriptor", "@" + strings.Repeat("x", 900), 80, 18, true},
		{"every", "@every " + strings.Repeat("x", 900), 80, 24, true},
		{"every short screen", "@every " + strings.Repeat("x", 900), 80, 9, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := executeRecord(`{}`)
			rec.Definition.Trigger = cron.Trigger{Kind: "cron", Cron: "0 9 * * *"}
			m, _ := openEdit(t, rec)
			m.width, m.height = tc.width, tc.height
			m.cron.form.val[cfCron] = tc.expression
			m.cron.form.focusField(cfCron)
			_, _, err := m.cron.form.build(cronUIDResolver(nil))
			require.Error(t, err)
			m, cmd := press(m, ctrlKey('o'))
			require.Nil(t, cmd)
			if !tc.long {
				require.Contains(t, strings.Join(strings.Fields(stripANSI(m.viewBody())), ""), strings.Join(strings.Fields(err.Error()), ""))
				return
			}
			view := stripANSI(m.View().Content)
			require.LessOrEqual(t, len(strings.Split(view, "\n")), m.height, "%s", view)
			require.Contains(t, view, "ctrl+o")
			require.Contains(t, view, "▶ Cron:")
			require.Contains(t, view, "…")
			if tc.name == "descriptor" {
				require.Contains(t, view, "unrecognized descriptor")
			} else {
				require.Contains(t, strings.Join(strings.Fields(view), ""), strings.Join(strings.Fields("adapter jobs can use @every 1s or longer; native recurring jobs use an interval trigger"), ""))
			}
		})
	}
}

func TestCronEditorReturnKeepsDraftOnErrorAndIgnoresClosedForm(t *testing.T) {
	m, _ := openEdit(t, executeRecord(`{}`))
	m.cron.form.focusField(cfPrompt)
	original, gen := m.cron.form.val[cfPrompt], m.nextFormGen
	m, _ = updateModel(m, editorReturnedMsg{formGen: gen, err: errors.New("editor failed")})
	require.Equal(t, original, m.cron.form.val[cfPrompt])
	require.Contains(t, m.cron.form.general, "editor failed")
	m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	m, _ = press(m, keyRune('n'))
	m.cron.form.focusField(cfBody)
	m, _ = updateModel(m, editorReturnedMsg{formGen: gen, content: "stale text"})
	require.Empty(t, m.cron.form.val[cfBody])
}
