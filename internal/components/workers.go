package components

import (
	"context"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/mcpevents"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
	"go.uber.org/fx"
)

const (
	defaultFederationInterval = 30 * time.Second
	defaultGitHubSyncInterval = 5 * time.Minute
	issueSyncInterval         = 30 * time.Second
)

// IndexWorkers provides the workers that keep the semantic-search index
// current. They are empty when the graph's reconciler is nil.
var IndexWorkers = fx.Module("index-workers", fx.Provide(workers(newEmbeddingWorkers)))

// SyncWorkers provides hub synchronization, the seven integrations, the
// sweepers, and MCP Events delivery.
var SyncWorkers = fx.Module("sync-workers", fx.Provide(
	workers(newFederationWorkers),
	worker(NewGitHubSyncWorker),
	worker(NewNotionSyncWorker),
	worker(NewPlaneSyncWorker),
	worker(NewLinearSyncWorker),
	worker(NewTwentySyncWorker),
	worker(NewTodoistSyncWorker),
	worker(NewTickTickSyncWorker),
	workers(newSweeperWorkers),
	workers(newMCPEventsWorkers),
))

func worker(constructor any) any {
	return fx.Annotate(constructor, fx.ResultTags(`group:"workers"`))
}

func workers(constructor any) any {
	return fx.Annotate(constructor, fx.ResultTags(`group:"workers,flatten"`))
}

// WorkerParams is what every worker is built from.
type WorkerParams struct {
	fx.In

	Store     db.Storage
	Publisher daemon.EventPublisher
	Host      Host
}

// publish hands a worker's committed events to the event stream and hooks.
func (p WorkerParams) publish(_ context.Context, projectID int64, events []db.Event, fork activity.Admission) error {
	p.Publisher.EventsFrom(projectID, events, fork)
	return nil
}

// report returns the callback a worker calls for a pass that failed.
func (p WorkerParams) report(worker string) func(error) {
	return func(err error) {
		if p.Host.WorkerError != nil {
			p.Host.WorkerError(worker, err)
		}
	}
}

func orStandard[C any](build func(C) Runner, standard func(C) Runner) func(C) Runner {
	if build != nil {
		return build
	}
	return standard
}

// NewGitHubSyncWorker returns the worker that runs GitHub issue sync.
func NewGitHubSyncWorker(p WorkerParams, sync GitHubSync) Worker {
	interval := p.Host.GitHubSyncInterval
	if interval <= 0 {
		interval = defaultGitHubSyncInterval
	}
	build := orStandard(p.Host.SyncRunners.GitHub, func(c githubsync.RunnerConfig) Runner { return githubsync.NewRunner(c) })
	return Worker{Name: "github-sync", Run: build(githubsync.RunnerConfig{
		Store: p.Store, Fetcher: sync.Fetcher, Progress: sync.Progress, Logger: p.Host.Logger,
		Interval: interval, Wake: sync.wake, DrainAdmission: p.Host.DrainAdmission, EventSinkFrom: p.publish,
	}).Run}
}

// NewNotionSyncWorker returns the worker that runs Notion issue sync.
func NewNotionSyncWorker(p WorkerParams, sync NotionSync) Worker {
	build := orStandard(p.Host.SyncRunners.Notion, func(c notionsync.RunnerConfig) Runner { return notionsync.NewRunner(c) })
	return Worker{Name: "notion-sync", Run: build(notionsync.RunnerConfig{
		Store: p.Store, Fetcher: sync.Fetcher, Progress: sync.Progress, Logger: p.Host.Logger,
		Interval: issueSyncInterval, Wake: sync.wake, DrainAdmission: p.Host.DrainAdmission, EventSinkFrom: p.publish,
	}).Run}
}

// NewPlaneSyncWorker returns the worker that runs Plane issue sync.
func NewPlaneSyncWorker(p WorkerParams, sync PlaneSync) Worker {
	build := orStandard(p.Host.SyncRunners.Plane, func(c planesync.RunnerConfig) Runner { return planesync.NewRunner(c) })
	return Worker{Name: "plane-sync", Run: build(planesync.RunnerConfig{
		Store: p.Store, Fetcher: sync.Fetcher, Progress: sync.Progress, Logger: p.Host.Logger,
		Interval: issueSyncInterval, Wake: sync.wake, DrainAdmission: p.Host.DrainAdmission, EventSinkFrom: p.publish,
	}).Run}
}

// NewLinearSyncWorker returns the worker that runs Linear issue sync.
func NewLinearSyncWorker(p WorkerParams, sync LinearSync) Worker {
	build := orStandard(p.Host.SyncRunners.Linear, func(c linearsync.RunnerConfig) Runner { return linearsync.NewRunner(c) })
	return Worker{Name: "linear-sync", Run: build(linearsync.RunnerConfig{
		Store: p.Store, Fetcher: sync.Fetcher, Progress: sync.Progress, Logger: p.Host.Logger,
		Interval: issueSyncInterval, Wake: sync.wake, DrainAdmission: p.Host.DrainAdmission, EventSinkFrom: p.publish,
	}).Run}
}

// NewTwentySyncWorker returns the worker that runs Twenty issue sync.
func NewTwentySyncWorker(p WorkerParams, sync TwentySync) Worker {
	build := orStandard(p.Host.SyncRunners.Twenty, func(c twentysync.RunnerConfig) Runner { return twentysync.NewRunner(c) })
	return Worker{Name: "twenty-sync", Run: build(twentysync.RunnerConfig{
		Store: p.Store, Fetcher: sync.Fetcher, Progress: sync.Progress, Logger: p.Host.Logger,
		Interval: issueSyncInterval, Wake: sync.wake, DrainAdmission: p.Host.DrainAdmission, EventSinkFrom: p.publish,
	}).Run}
}

// NewTodoistSyncWorker returns the worker that runs Todoist issue sync.
func NewTodoistSyncWorker(p WorkerParams, sync TodoistSync) Worker {
	build := orStandard(p.Host.SyncRunners.Todoist, func(c todoistsync.RunnerConfig) Runner { return todoistsync.NewRunner(c) })
	return Worker{Name: "todoist-sync", Run: build(todoistsync.RunnerConfig{
		Store: p.Store, Fetcher: sync.Fetcher, Progress: sync.Progress, Logger: p.Host.Logger,
		Interval: issueSyncInterval, Wake: sync.wake, DrainAdmission: p.Host.DrainAdmission, EventSinkFrom: p.publish,
	}).Run}
}

// NewTickTickSyncWorker returns the worker that runs TickTick issue sync.
func NewTickTickSyncWorker(p WorkerParams, sync TickTickSync) Worker {
	build := orStandard(p.Host.SyncRunners.TickTick, func(c tickticksync.RunnerConfig) Runner { return tickticksync.NewRunner(c) })
	return Worker{Name: "ticktick-sync", Run: build(tickticksync.RunnerConfig{
		Store: p.Store, Fetcher: sync.Fetcher, Progress: sync.Progress, Logger: p.Host.Logger,
		Interval: issueSyncInterval, Wake: sync.wake, DrainAdmission: p.Host.DrainAdmission, EventSinkFrom: p.publish,
	}).Run}
}

type federationParams struct {
	fx.In

	Worker      WorkerParams
	Credentials config.FederationCredentialStore
	Wake        *federation.WakeQueue
	Retries     *federation.SyncRetries
}

// newFederationWorkers returns the hub sync runner and the worker that wakes
// it for local events. The subscription starts here, before either runs, so
// no event committed after startup is missed.
func newFederationWorkers(p federationParams) []Worker {
	host, store, publisher := p.Worker.Host, p.Worker.Store, p.Worker.Publisher
	interval := host.FederationInterval
	if interval <= 0 {
		interval = defaultFederationInterval
	}
	runner := &federation.Runner{
		DB:             store,
		Credentials:    p.Credentials,
		Interval:       interval,
		Wake:           p.Wake,
		DrainAdmission: host.DrainAdmission,
		Retries:        p.Retries,
		OnError:        p.Worker.report("federation"),
		OnSyncComplete: host.FederationSynced,
		OnPulledEventsFrom: func(projectID int64, events []db.Event, fork activity.Admission) {
			publisher.EventsFrom(projectID, events, fork)
		},
	}
	if host.SyncOutcome != nil {
		runner.OnSpokeResult = func(projectID int64, err error) { host.SyncOutcome("federation", projectID, err) }
	}
	forward := daemon.SubscribeFederationWakes(publisher.Broadcaster, store, p.Wake.WakeProject, p.Wake.WakeAll)
	return []Worker{
		{Name: "federation", Run: runner.Run},
		{Name: "federation-wake", Run: func(ctx context.Context) error {
			forward(ctx)
			return nil
		}},
	}
}

func newSweeperWorkers(p WorkerParams) []Worker {
	claims := daemon.NewTimedClaimSweeper(p.Store, p.Publisher)
	claims.IdleAdmission = p.Host.DrainAdmission
	claims.OnError = p.report("timed-claim")
	due := daemon.NewDueNotificationSweeper(p.Store, p.Publisher, "")
	due.LiveDefaultTimezone = p.Host.Timezone
	due.IdleAdmission = p.Host.DrainAdmission
	due.OnError = p.report("due-notification")
	assignments := daemon.NewAssignmentSweeper(p.Store, p.Publisher)
	assignments.IdleAdmission = p.Host.DrainAdmission
	assignments.OnError = p.report("assignment-expiry")
	return []Worker{
		{Name: "timed-claim", Run: claims.Run},
		{Name: "due-notification", Run: due.Run},
		{Name: "assignment-expiry", Run: assignments.Run},
	}
}

// newMCPEventsWorkers returns the Events delivery worker when Events can
// deliver. A disabled service has nothing to run.
func newMCPEventsWorkers(events *mcpevents.Service) []Worker {
	if events == nil || !events.Availability().Enabled {
		return nil
	}
	return []Worker{{Name: "mcp-events", Run: events.Run}}
}

// newEmbeddingWorkers returns the reconciler and the worker that wakes it for
// every committed event, so new and edited issues are embedded promptly. The
// subscription starts here, before either runs.
func newEmbeddingWorkers(reconciler *daemon.Reconciler, broadcaster *daemon.EventBroadcaster) []Worker {
	if reconciler == nil {
		return nil
	}
	return []Worker{
		{Name: "embeddings", Run: reconciler.Run},
		newEventWakeWorker("embedding-wake", broadcaster, reconciler.Wake),
	}
}

// newEventWakeWorker returns a worker that calls wake for every committed
// event. It subscribes here, before the worker runs.
func newEventWakeWorker(name string, broadcaster *daemon.EventBroadcaster, wake func()) Worker {
	sub := broadcaster.Subscribe(daemon.SubFilter{})
	return Worker{Name: name, Run: func(ctx context.Context) error {
		defer func() { sub.Unsub() }()
		for {
			select {
			case <-ctx.Done():
				return nil
			case msg, ok := <-sub.Ch:
				if !ok {
					// The broadcaster dropped a subscriber that fell behind.
					// Events were missed, so subscribe again and wake once.
					sub = broadcaster.Subscribe(daemon.SubFilter{})
					wake()
					continue
				}
				if msg.Kind == daemon.StreamKindEvent {
					wake()
				}
			}
		}
	}}
}
