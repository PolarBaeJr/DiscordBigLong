package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
)

type application struct {
	cfg          config
	store        *Store
	journal      *Journal
	client       *disgobot.Client
	gateway      *discordAPI
	http         *http.Client
	embed        *embedder
	runCtx       context.Context
	fatal        chan error
	conversation *conversation
	catchups     catchupGuards

	mu        sync.Mutex
	installed map[string]bool
	closed    bool
	pending   map[string]chan struct{}
	active    map[string]bool
	tasks     sync.WaitGroup
}

func (a *application) setInstalled(id string, enabled bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if enabled {
		a.installed[id] = true
	} else {
		delete(a.installed, id)
	}
}
func (a *application) isInstalled(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.installed[id]
}
func (a *application) task(id, key string, fn func(<-chan struct{}) error) {
	a.mu.Lock()
	if a.closed || (id != "" && a.active[id]) {
		a.mu.Unlock()
		return
	}
	if id != "" {
		a.active[id] = true
	}
	var previous, done chan struct{}
	if key != "" {
		previous = a.pending[key]
		done = make(chan struct{})
		a.pending[key] = done
	}
	a.tasks.Add(1)
	a.mu.Unlock()
	go func() {
		defer a.tasks.Done()
		defer func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if id != "" {
				delete(a.active, id)
			}
			if done != nil {
				close(done)
				if a.pending[key] == done {
					delete(a.pending, key)
				}
			}
		}()
		if err := fn(previous); err != nil && a.runCtx.Err() == nil {
			report("discord_event_failed", err)
		}
	}()
}
func (a *application) observeUpdate(e *events.GuildChannelUpdate) {
	o := regularChannel(e.Channel, nowISO())
	if o == nil {
		return
	}
	old := regularChannel(e.OldChannel, o.ObservedAt)
	if old != nil && old.Adult == o.Adult {
		return
	}
	a.task("", "intake:"+o.ChannelID, func(previous <-chan struct{}) error {
		if err := waitPrevious(a.runCtx, previous); err != nil {
			return err
		}
		return a.journal.append(Entry{Kind: "channel", Channel: o})
	})
}
func waitPrevious(ctx context.Context, ch <-chan struct{}) error {
	if ch == nil {
		return ctx.Err()
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (a *application) receive(e *events.GenericMessage, peerFinal bool) {
	m := e.Message
	if m.Author.ID == a.client.ApplicationID || m.WebhookID != nil {
		return
	}
	ch := e.ChannelID.String()
	if e.GuildID == nil {
		if !peerFinal && regular(m) && !m.Author.Bot && a.cfg.Allowed[m.Author.ID.String()] {
			a.task("dm:"+m.ID.String(), "", func(<-chan struct{}) error { return a.dm(a.runCtx, m) })
		}
		return
	}
	installed := a.isInstalled(ch)
	if peerFinal {
		// Edits may omit the author. Resolve those only in installed channels.
		if !installed || m.EditedTimestamp == nil || m.Content == thinkingText ||
			(m.Author.ID != 0 && (!m.Author.Bot || !a.cfg.Peers.IDs[m.Author.ID.String()])) {
			return
		}
	} else if !regular(m) || (m.Author.Bot && (!installed || !a.cfg.Peers.IDs[m.Author.ID.String()])) {
		return
	}
	observed := nowISO()
	cached, ok := a.client.Caches.Channel(e.ChannelID)
	o := regularChannel(cached, observed)
	if ok && o == nil {
		return
	}
	a.task("", "intake:"+ch, func(previous <-chan struct{}) error {
		if err := waitPrevious(a.runCtx, previous); err != nil {
			return err
		}
		if peerFinal && (m.Author.ID == 0 || m.CreatedAt.IsZero() || m.Content == "") {
			current, err := a.gateway.client.Rest.GetMessage(m.ChannelID, m.ID, rest.WithCtx(a.runCtx))
			if err != nil {
				return err
			}
			m = *current
		}
		if !regular(m) || (peerFinal && (!m.Author.Bot || !a.cfg.Peers.IDs[m.Author.ID.String()] || m.Content == thinkingText)) {
			return nil
		}
		if o == nil {
			channel, err := a.gateway.channel(a.runCtx, e.ChannelID)
			if err != nil {
				return err
			}
			o = regularChannel(channel, observed)
			if o == nil {
				return nil
			}
		}
		pending := m.Author.Bot && m.Content == thinkingText
		trigger, reason := "", ""
		var lookupFailed bool
		var dependency string
		if pending {
			reason = "peer_thinking"
		} else {
			var reference *discord.Message
			trigger, reference, lookupFailed = a.gateway.trigger(a.runCtx, m, installed)
			if reference != nil && reference.Author.ID == a.client.ApplicationID && reference.Content == thinkingText &&
				reference.MessageReference != nil && reference.MessageReference.MessageID != nil {
				dependency = reference.MessageReference.MessageID.String()
			}
		}
		if !installed && trigger == "" {
			return nil
		}
		data := snapshot(m, "user")
		return a.journal.append(Entry{Kind: "incoming", Channel: o, MessageID: data.ID, Message: &data, Trigger: trigger,
			Installed: &installed, PeerPending: pending, PeerFinal: peerFinal, LookupFailed: lookupFailed, IntakeReason: reason, DependencyID: dependency})
	})
}
func (a *application) interaction(e *events.ApplicationCommandInteractionCreate) {
	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		return
	}
	u := e.User()
	name := u.EffectiveName()
	if member := e.Member(); member != nil {
		name = first(val(member.Nick), name)
	}
	ch := e.Channel().MessageChannel
	var chID *string
	if ch != nil {
		chID = ptr(ch.ID().String())
	}
	i := Invocation{ID: e.ID().String(), GuildID: textID(e.GuildID()), ChannelID: chID, ActorID: u.ID.String(),
		Nickname: name, Name: data.CommandName(), At: iso(e.CreatedAt())}
	if i.Name == "remember" {
		i.Input = ptr(data.String("content"))
	}
	p := val(e.AppPermissions())
	o := regularChannel(ch, nowISO())
	if o != nil {
		// The interaction channel can be partial. Trust the interaction's
		// guild ID and resolve the channel after acknowledging the command.
		o.GuildID = val(i.GuildID)
		if o.GuildID == "" {
			o = nil
		}
	}
	w := interactionWork{event: e, i: i, channel: o, isBotDM: e.Context() == discord.InteractionContextTypeBotDM ||
		(ch != nil && ch.Type() == discord.ChannelTypeDM),
		canInstall:  p.Has(discord.PermissionViewChannel, discord.PermissionSendMessages, discord.PermissionReadMessageHistory),
		canRemember: p.Has(discord.PermissionViewChannel)}
	if i.Name == "catchup" {
		w.hours = data.Int("hours")
	}
	if member := e.Member(); member != nil {
		w.canCatchup = catchupPermissions(member.Permissions, p)
		w.allowedInstall = member.Permissions.Has(discord.PermissionManageChannels) ||
			member.Permissions.Has(discord.PermissionAdministrator)
	}
	key := ""
	if o != nil && (i.Name == "install" || i.Name == "uninstall") {
		key = "install:" + o.ChannelID
	}
	a.task(i.ID, key, func(previous <-chan struct{}) error {
		w.previous = previous
		return a.command(a.runCtx, w)
	})
}

func service(ctx context.Context, c config) error {
	p, err := loadPrompts()
	if err != nil {
		return err
	}
	db, err := openStore(c.DB)
	if err != nil {
		return err
	}
	defer db.db.Close()
	j, err := openJournal(c.SpoolDir, db.apply)
	if err != nil {
		return err
	}
	defer j.close()
	startup, cancelStartup := context.WithTimeout(ctx, 90*time.Second)
	defer cancelStartup()
	if db.duck {
		if err := db.migrate(startup); err != nil {
			return err
		}
	}
	if err := db.verify(startup); err != nil {
		return err
	}
	if err := j.flush(startup); err != nil {
		return err
	}
	if err := db.recover(startup); err != nil {
		return err
	}
	installed, err := db.installed(startup)
	if err != nil {
		return err
	}
	runCtx, stopRun := context.WithCancel(context.Background())
	defer stopRun()
	queueCtx, stopQueue := context.WithCancel(context.Background())
	defer stopQueue()
	flushCtx, stopFlush := context.WithCancel(context.Background())
	defer stopFlush()
	a := &application{cfg: c, store: db, journal: j, http: serviceHTTP(), runCtx: runCtx, fatal: make(chan error, 1),
		installed: map[string]bool{}, pending: map[string]chan struct{}{}, active: map[string]bool{}}
	for _, id := range installed {
		a.installed[id] = true
	}
	a.embed = newEmbedder(c.Embed, a.http)
	ready := make(chan struct{})
	var initOnce sync.Once
	client, err := makeDiscord(c.Credentials,
		disgobot.WithEventListenerFunc(func(e *events.Ready) {
			slog.Info("ready", "bot_id", e.User.ID.String(), "concurrency", c.Concurrency)
			initOnce.Do(func() { close(ready) })
		}),
		disgobot.WithEventListenerFunc(func(e *events.MessageCreate) { a.receive(e.GenericMessage, false) }),
		disgobot.WithEventListenerFunc(func(e *events.MessageUpdate) { a.receive(e.GenericMessage, true) }),
		disgobot.WithEventListenerFunc(a.observeUpdate), disgobot.WithEventListenerFunc(a.interaction))
	if err != nil {
		return err
	}
	a.client = client
	a.gateway = &discordAPI{client: client, peers: c.Peers.IDs}
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		a.flushLoop(flushCtx)
	}()
	builder := &contextBuilder{store: db, discord: a.gateway, botID: client.ApplicationID.String(), embed: a.embed,
		historyLimit: c.History, memoryLimit: c.Memory, imageLimit: c.Images, similarity: c.Similarity}
	if c.OCR {
		builder.ocr = &imageReader{sem: make(chan struct{}, 1), client: a.http}
	}
	model := newModel(c, a.http)
	model.cachePrefixes = []string{p.General, p.Adult, p.Filter}
	conversation := &conversation{model: model, p: p, searchRoot: c.SearchURL, client: a.http}
	a.conversation = conversation
	if a.embed != nil {
		conversation.memory = builder
	}
	worker := &turnWorker{store: db, journal: j, discord: a.gateway, context: builder, conversation: conversation, peers: c.Peers}
	builder.summaries = c.Summary
	if c.Summary {
		loc, _ := time.LoadLocation(c.Catchup.Timezone)
		s := &summarizer{store: db, model: model, journal: j, historyLimit: c.History, trigger: c.SummaryTrigger, loc: loc,
			botID: client.ApplicationID.String(), now: time.Now, sem: make(chan struct{}, 1), next: map[string]time.Time{}}
		worker.summarize = func(t Turn) {
			a.task("summary:"+t.Scope.ChannelID, "", func(<-chan struct{}) error { s.run(a.runCtx, t); return nil })
		}
	}
	if err := client.OpenGateway(startup); err != nil {
		stopFlush()
		<-flushDone
		closing, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client.Close(closing)
		return errors.New("could not open Discord Gateway")
	}
	workerDone := make(chan error, 1)
	go func() {
		select {
		case <-ready:
			workerDone <- schedule(queueCtx, runCtx, c.Concurrency, db, worker.process)
		case <-queueCtx.Done():
			workerDone <- nil
		}
	}()
	var runErr error
	workerExited := false
	select {
	case <-ctx.Done():
	case runErr = <-a.fatal:
	case runErr = <-workerDone:
		workerExited = true
	case <-startup.Done():
		// The startup context limits database access and opening the socket;
		// once ready, the service stays running until a stop signal.
		select {
		case <-ready:
			select {
			case <-ctx.Done():
			case runErr = <-a.fatal:
			case runErr = <-workerDone:
				workerExited = true
			}
		default:
			runErr = errors.New("Discord did not send READY")
		}
	}
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	stopQueue()
	grace, cancelGrace := context.WithTimeout(context.Background(), 24*time.Second)
	defer cancelGrace()
	stopOnTimeout := context.AfterFunc(grace, stopRun)
	defer stopOnTimeout()
	if !workerExited {
		select {
		case err := <-workerDone:
			if runErr == nil {
				runErr = err
			}
		case <-grace.Done():
			stopRun()
			<-workerDone
		}
	}
	tasksDone := make(chan struct{})
	go func() { a.tasks.Wait(); close(tasksDone) }()
	select {
	case <-tasksDone:
	case <-grace.Done():
		stopRun()
		<-tasksDone
	}
	stopFlush()
	<-flushDone
	closing, cancelClose := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancelClose()
	if err := j.flush(closing); err != nil {
		report("journal_shutdown_flush_failed", err)
	}
	client.Close(closing)
	return runErr
}
func (a *application) flushLoop(ctx context.Context) {
	failed := false
	for ctx.Err() == nil {
		run, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := a.journal.flush(run)
		cancel()
		if ctx.Err() != nil {
			return
		}
		delay := 150 * time.Millisecond
		if err != nil {
			if !failed {
				report("journal_flush_failed", err)
			}
			var storage *journalError
			if errors.As(err, &storage) {
				select {
				case a.fatal <- fmt.Errorf("spool cannot be replayed: %w", err):
				default:
				}
				return
			}
			failed, delay = true, time.Second
		} else if failed {
			slog.Info("journal_recovered")
			failed = false
		}
		timer := time.NewTimer(delay)
		if failed {
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
		} else {
			select {
			case <-ctx.Done():
			case <-timer.C:
			case <-a.journal.wake:
			}
		}
		timer.Stop()
	}
}
