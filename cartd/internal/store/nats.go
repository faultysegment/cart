package store

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	EventsStreamName = "CART_EVENTS"
	WorkStreamName   = "CART_WORK"
	EffectCacheKV    = "CART_EFFECT_CACHE"
	ReplayIndexKV    = "CART_REPLAY_INDEX"
	RunsMetaKV       = "CART_RUNS"
)

// StoredEvent is a single persisted event from CART_EVENTS.
type StoredEvent struct {
	Seq       uint64
	RunID     string
	Subject   string
	Timestamp time.Time
	Payload   []byte
}

// WorkMsg is a unit of work delivered from CART_WORK.
type WorkMsg struct {
	Subject string
	Payload []byte
}

// Store owns the in-process NATS JetStream server, KV buckets, and content-addressed BlobStore.
type Store struct {
	ns          *server.Server
	nc          *nats.Conn
	js          jetstream.JetStream
	events      jetstream.Stream
	work        jetstream.Stream
	effectCache jetstream.KeyValue
	replayIndex jetstream.KeyValue
	runsMeta    jetstream.KeyValue
	blobs       *BlobStore
}

// Open boots an embedded in-process NATS JetStream server backed by stateDir with DontListen=true.
func Open(stateDir string) (*Store, error) {
	if stateDir == "" {
		return nil, fmt.Errorf("stateDir is required")
	}
	jsDir := filepath.Join(stateDir, "jetstream")
	if err := os.MkdirAll(jsDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir jetstream dir: %w", err)
	}
	blobs, err := NewBlobStore(filepath.Join(stateDir, "blobs"))
	if err != nil {
		return nil, err
	}

	opts := &server.Options{
		ServerName: "cartd-embedded",
		DontListen: true,
		JetStream:  true,
		StoreDir:   jsDir,
		NoSigs:     true,
		NoLog:      true,
	}
	ns, err := server.NewServer(opts)
	if err != nil {
		return nil, fmt.Errorf("create embedded nats server: %w", err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		ns.Shutdown()
		return nil, fmt.Errorf("embedded nats server failed to become ready")
	}

	nc, err := nats.Connect("", nats.InProcessServer(ns))
	if err != nil {
		ns.Shutdown()
		return nil, fmt.Errorf("connect in-process nats: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		ns.Shutdown()
		return nil, fmt.Errorf("init jetstream: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	eventsStream, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       EventsStreamName,
		Subjects:   []string{"runs.*.events"},
		Storage:    jetstream.FileStorage,
		Retention:  jetstream.LimitsPolicy,
		Duplicates: 24 * time.Hour,
	})
	if err != nil {
		nc.Close()
		ns.Shutdown()
		return nil, fmt.Errorf("create events stream: %w", err)
	}

	workStream, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       WorkStreamName,
		Subjects:   []string{"work.>"},
		Storage:    jetstream.FileStorage,
		Retention:  jetstream.WorkQueuePolicy,
		Duplicates: 24 * time.Hour,
	})
	if err != nil {
		nc.Close()
		ns.Shutdown()
		return nil, fmt.Errorf("create work stream: %w", err)
	}

	effectKV, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:  EffectCacheKV,
		Storage: jetstream.FileStorage,
	})
	if err != nil {
		nc.Close()
		ns.Shutdown()
		return nil, fmt.Errorf("create effect cache kv: %w", err)
	}

	replayKV, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:  ReplayIndexKV,
		Storage: jetstream.FileStorage,
	})
	if err != nil {
		nc.Close()
		ns.Shutdown()
		return nil, fmt.Errorf("create replay index kv: %w", err)
	}

	runsKV, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:  RunsMetaKV,
		Storage: jetstream.FileStorage,
	})
	if err != nil {
		nc.Close()
		ns.Shutdown()
		return nil, fmt.Errorf("create runs meta kv: %w", err)
	}

	return &Store{
		ns:          ns,
		nc:          nc,
		js:          js,
		events:      eventsStream,
		work:        workStream,
		effectCache: effectKV,
		replayIndex: replayKV,
		runsMeta:    runsKV,
		blobs:       blobs,
	}, nil
}

// Close flushes and shuts down the embedded NATS server cleanly.
func (s *Store) Close() {
	if s.nc != nil {
		_ = s.nc.Flush()
		s.nc.Close()
	}
	if s.ns != nil {
		s.ns.Shutdown()
		s.ns.WaitForShutdown()
	}
}

// Blobs returns the content-addressed BlobStore.
func (s *Store) Blobs() *BlobStore { return s.blobs }

func runEventSubject(runID string) string {
	return fmt.Sprintf("runs.%s.events", runID)
}

// AppendEvent appends an event to runs.<runID>.events with optional Nats-Msg-Id deduplication.
// It returns the stream sequence number and whether JetStream deduplicated the message.
func (s *Store) AppendEvent(ctx context.Context, runID string, msgID string, payload []byte) (uint64, bool, error) {
	var opts []jetstream.PublishOpt
	if msgID != "" {
		opts = append(opts, jetstream.WithMsgID(msgID))
	}
	ack, err := s.js.Publish(ctx, runEventSubject(runID), payload, opts...)
	if err != nil {
		return 0, false, fmt.Errorf("append event for %q: %w", runID, err)
	}
	return ack.Sequence, ack.Duplicate, nil
}

// ReadEvents reads all currently persisted events for runID with stream sequence >= fromSeq.
func (s *Store) ReadEvents(ctx context.Context, runID string, fromSeq uint64) ([]StoredEvent, error) {
	subj := runEventSubject(runID)
	lastMsg, err := s.events.GetLastMsgForSubject(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check last event for %q: %w", runID, err)
	}
	if fromSeq > lastMsg.Sequence {
		return nil, nil
	}

	cfg := jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{subj},
		DeliverPolicy:  jetstream.DeliverAllPolicy,
	}
	if fromSeq > 1 {
		cfg.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
		cfg.OptStartSeq = fromSeq
	}
	cons, err := s.events.OrderedConsumer(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("ordered consumer for %q: %w", runID, err)
	}

	var out []StoredEvent
	for {
		batch, err := cons.FetchNoWait(128)
		if err != nil {
			return nil, fmt.Errorf("fetch events for %q: %w", runID, err)
		}
		count := 0
		for msg := range batch.Messages() {
			meta, err := msg.Metadata()
			if err != nil {
				return nil, err
			}
			out = append(out, StoredEvent{
				Seq:       meta.Sequence.Stream,
				RunID:     runID,
				Subject:   msg.Subject(),
				Timestamp: meta.Timestamp,
				Payload:   append([]byte(nil), msg.Data()...),
			})
			count++
		}
		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrTimeout) {
			return nil, err
		}
		if count == 0 || (len(out) > 0 && out[len(out)-1].Seq >= lastMsg.Sequence) {
			break
		}
	}
	return out, nil
}

// SubscribeEvents streams historical events from fromSeq followed by live appended events for runID.
func (s *Store) SubscribeEvents(ctx context.Context, runID string, fromSeq uint64) (<-chan StoredEvent, func(), error) {
	subj := runEventSubject(runID)
	cfg := jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{subj},
		DeliverPolicy:  jetstream.DeliverAllPolicy,
	}
	if fromSeq > 1 {
		cfg.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
		cfg.OptStartSeq = fromSeq
	}
	cons, err := s.events.OrderedConsumer(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("subscribe ordered consumer for %q: %w", runID, err)
	}

	ch := make(chan StoredEvent, 128)
	stopCh := make(chan struct{})
	var closeOnce sync.Once
	var cc jetstream.ConsumeContext
	stop := func() {
		closeOnce.Do(func() {
			close(stopCh)
			if cc != nil {
				cc.Stop()
				<-cc.Closed()
			}
			close(ch)
		})
	}

	cc, err = cons.Consume(func(msg jetstream.Msg) {
		select {
		case <-stopCh:
			return
		case <-ctx.Done():
			return
		default:
		}
		meta, err := msg.Metadata()
		if err != nil {
			return
		}
		ev := StoredEvent{
			Seq:       meta.Sequence.Stream,
			RunID:     runID,
			Subject:   msg.Subject(),
			Timestamp: meta.Timestamp,
			Payload:   append([]byte(nil), msg.Data()...),
		}
		select {
		case ch <- ev:
		case <-stopCh:
		case <-ctx.Done():
		}
	})
	if err != nil {
		return nil, nil, fmt.Errorf("consume events for %q: %w", runID, err)
	}
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ch, stop, nil
}

// EnqueueWork publishes a deduplicated job into the CART_WORK WorkQueue stream.
func (s *Store) EnqueueWork(ctx context.Context, subject string, msgID string, payload []byte) error {
	var opts []jetstream.PublishOpt
	if msgID != "" {
		opts = append(opts, jetstream.WithMsgID(msgID))
	}
	if _, err := s.js.Publish(ctx, subject, payload, opts...); err != nil {
		return fmt.Errorf("enqueue work %q: %w", subject, err)
	}
	return nil
}

// ConsumeWork creates a durable consumer on CART_WORK with bounded concurrency (maxAckPending)
// and dispatches messages concurrently up to that cap, sending periodic InProgress heartbeats.
func (s *Store) ConsumeWork(
	ctx context.Context,
	consumerName string,
	filterSubject string,
	maxAckPending int,
	handler func(context.Context, WorkMsg) error,
) (func(), error) {
	if maxAckPending < 1 {
		maxAckPending = 1
	}
	cons, err := s.work.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       consumerName,
		FilterSubject: filterSubject,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
		MaxAckPending: maxAckPending,
	})
	if err != nil {
		return nil, fmt.Errorf("create work consumer %q: %w", consumerName, err)
	}

	sem := make(chan struct{}, maxAckPending)
	workerCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup

	cc, err := cons.Consume(func(msg jetstream.Msg) {
		if workerCtx.Err() != nil {
			_ = msg.Nak()
			return
		}
		select {
		case sem <- struct{}{}:
		case <-workerCtx.Done():
			_ = msg.Nak()
			return
		}
		if workerCtx.Err() != nil {
			<-sem
			_ = msg.Nak()
			return
		}
		wg.Add(1)
		go func(m jetstream.Msg) {
			defer wg.Done()
			defer func() { <-sem }()

			hbDone := make(chan struct{})
			go func() {
				t := time.NewTicker(10 * time.Second)
				defer t.Stop()
				for {
					select {
					case <-t.C:
						_ = m.InProgress()
					case <-hbDone:
						return
					case <-workerCtx.Done():
						return
					}
				}
			}()

			err := handler(workerCtx, WorkMsg{
				Subject: m.Subject(),
				Payload: append([]byte(nil), m.Data()...),
			})
			close(hbDone)
			if err != nil {
				numDelivered := uint64(1)
				if meta, mErr := m.Metadata(); mErr == nil && meta.NumDelivered > 0 {
					numDelivered = meta.NumDelivered
				}
				delay := workNakDelay(numDelivered)
				log.Printf("work consumer %q subject %q delivery %d failed (retrying in %s): %v", consumerName, m.Subject(), numDelivered, delay, err)
				_ = m.NakWithDelay(delay)
				return
			}
			_ = m.Ack()
		}(msg)
	})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("consume work %q: %w", consumerName, err)
	}

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			cc.Stop()
			<-cc.Closed()
			wg.Wait()
		})
	}
	return stop, nil
}

func workNakDelay(numDelivered uint64) time.Duration {
	const (
		baseDelay = 250 * time.Millisecond
		maxDelay  = 5 * time.Second
	)
	if numDelivered <= 1 {
		return baseDelay
	}
	delay := baseDelay
	for i := uint64(1); i < numDelivered; i++ {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	return delay
}

// GetEffectCache retrieves a cached hermetic Oracle result by key.
func (s *Store) GetEffectCache(ctx context.Context, key string) ([]byte, bool, error) {
	return kvGet(ctx, s.effectCache, key)
}

// PutEffectCache stores a hermetic Oracle result by key.
func (s *Store) PutEffectCache(ctx context.Context, key string, val []byte) error {
	_, err := s.effectCache.Put(ctx, key, val)
	return err
}

// GetReplayIndex retrieves a cached accepted step for prefix replay by key.
func (s *Store) GetReplayIndex(ctx context.Context, key string) ([]byte, bool, error) {
	return kvGet(ctx, s.replayIndex, key)
}

// PutReplayIndex stores an accepted step mapping for prefix replay by key.
func (s *Store) PutReplayIndex(ctx context.Context, key string, val []byte) error {
	_, err := s.replayIndex.Put(ctx, key, val)
	return err
}

// PutRunMeta stores or updates run summary metadata under CART_RUNS.
func (s *Store) PutRunMeta(ctx context.Context, runID string, val []byte) error {
	_, err := s.runsMeta.Put(ctx, runID, val)
	return err
}

// GetRunMeta retrieves stored run summary metadata by runID.
func (s *Store) GetRunMeta(ctx context.Context, runID string) ([]byte, bool, error) {
	return kvGet(ctx, s.runsMeta, runID)
}

// ListRunMeta returns all stored run metadata entries from CART_RUNS.
func (s *Store) ListRunMeta(ctx context.Context) (map[string][]byte, error) {
	lister, err := s.runsMeta.ListKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("list run keys: %w", err)
	}
	out := make(map[string][]byte)
	for k := range lister.Keys() {
		v, ok, err := kvGet(ctx, s.runsMeta, k)
		if err != nil {
			return nil, err
		}
		if ok {
			out[k] = v
		}
	}
	return out, nil
}

func kvGet(ctx context.Context, kv jetstream.KeyValue, key string) ([]byte, bool, error) {
	entry, err := kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return append([]byte(nil), entry.Value()...), true, nil
}
