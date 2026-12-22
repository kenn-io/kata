package vector

import (
	"context"
	"errors"
	"sync"

	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kit/embedclient"
	kitvec "go.kenn.io/kit/vector"
)

// Chunking bounds what one encode input carries; the recipe itself no longer
// truncates. Runes approximate tokens loosely; 2000 runes keeps chunks well
// under common embedding-model context limits.
const (
	splitMaxRunes = embedding.RecipeSplitMaxRunes
	splitOverlap  = embedding.RecipeSplitOverlap
)

// Fill embeds every pending mirror document into the generation keyed by key.
// scanBatch <= 0 uses kit's default. batchOptions controls encode batching.
//
// Only an input rejection skips a document (poison-document stamping): kit
// classifies a failed response from its status and the provider's error code
// or message, and reports InputRejected only for an input that is too long or
// refused by policy. A 400 kit cannot attribute to the input (bad model,
// unsupported field, malformed request) and every non-400 error abort the
// fill, so the reconciler backs off instead of stamping the corpus as
// skipped. An auth failure never stamps anything.
func (ix *Index) Fill(ctx context.Context, key string, enc kitvec.EncodeFunc, scanBatch int, batchOptions []kitvec.BatchOption, onDocument func(bool)) (kitvec.FillStats, error) {
	return fill(ctx, ix.flowStore, key, enc, scanBatch, batchOptions, onDocument, nil, nil)
}

// A non-nil deferDocument leaves a document pending, rather than stamping it,
// when the encoder declines its batch before dispatch.
func fill(ctx context.Context, backing kitvec.Store[string, string], key string, enc kitvec.EncodeFunc, scanBatch int, batchOptions []kitvec.BatchOption, onDocument func(bool), prepare func(context.Context, kitvec.Pending[string]) ([]kitvec.PreparedChunk, error), deferDocument func(string, error) bool, extra ...kitvec.FillOption[string]) (kitvec.FillStats, error) {
	split := kitvec.SplitOptions{MaxRunes: splitMaxRunes, Overlap: splitOverlap}
	store := progressStore{Store: backing, onDocument: onDocument}
	options := []kitvec.FillOption[string]{
		kitvec.WithFillScanBatch[string](scanBatch),
		kitvec.WithFillSplit[string](split),
		kitvec.WithFillBatch[string](batchOptions...),
		kitvec.WithFillBatchErrorIsolation[string](func(err error) bool {
			return isInputRejected(err) || (deferDocument != nil && errors.Is(err, errDispatchDeferred))
		}),
		kitvec.WithFillEncodeError[string](func(doc string, err error) bool {
			return isInputRejected(err) || (deferDocument != nil && deferDocument(doc, err))
		}),
	}
	if prepare != nil {
		options = append(options, kitvec.WithFillPrepared[string](prepare))
	}
	return kitvec.Fill(ctx, store, key, enc, append(options, extra...)...)
}

func isInputRejected(err error) bool {
	apiErr, ok := errors.AsType[*embedclient.APIError](err)
	return ok && apiErr.InputRejected()
}

type progressStore struct {
	kitvec.Store[string, string]
	onDocument func(bool)
}

func (s progressStore) SaveVectors(ctx context.Context, gen, doc string, revision any, vectors []kitvec.ChunkVector) error {
	if err := s.Store.SaveVectors(ctx, gen, doc, revision, vectors); err != nil {
		return err
	}
	if s.onDocument != nil {
		s.onDocument(len(vectors) > 0)
	}
	return nil
}

// errDispatchDeferred leaves a document pending without aborting the fill.
// Kit isolates it to the deferred document; the other documents proceed.
var errDispatchDeferred = errors.New("document deferred before paid dispatch")

type preparedDocument struct {
	kitvec.Pending[string]
	texts []string
}

// Kit prepares a page before dispatching batches of chunk texts. Keep
// only that page's origins and deferrals, including for isolated retries.
type dispatchPage struct {
	dispatchMu sync.Mutex
	prepared   map[string]preparedDocument
	deferred   map[string]bool
}

func (s *dispatchPage) resetPage(size int) {
	s.prepared = make(map[string]preparedDocument, size)
	s.deferred = make(map[string]bool)
}

// beforeDispatch checks each encoder call, including isolated document
// retries. Retries and splits inside the provider client reuse that check.
func beforeDispatch(enc kitvec.EncodeFunc, check func(context.Context, []string) error) kitvec.EncodeFunc {
	if enc == nil {
		return nil
	}
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		if err := check(ctx, texts); err != nil {
			return nil, err
		}
		return enc(ctx, texts)
	}
}

// batchDocuments includes every possible owner of duplicate text and
// reports whether all inputs could be attributed to the prepared page.
// The caller holds dispatchMu across attribution and its live checks.
func (s *dispatchPage) batchDocuments(texts []string) ([]string, bool) {
	batch := make(map[string]bool, len(texts))
	for _, text := range texts {
		batch[text] = true
	}
	var ids []string
	for uid, doc := range s.prepared {
		matched := false
		for _, text := range doc.texts {
			if _, found := batch[text]; found {
				matched = true
				batch[text] = false
			}
		}
		if matched {
			ids = append(ids, uid)
		}
	}
	for _, unknown := range batch {
		if unknown {
			return ids, false
		}
	}
	return ids, true
}

// Kit reports a deferred batch against each document it isolates. A document
// that only shares chunk text with a deferred one also waits for the next fill.
func (s *dispatchPage) deferEncodedDocument(doc string, err error) bool {
	if !errors.Is(err, errDispatchDeferred) {
		return false
	}
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	s.deferred[doc] = true
	return true
}

func (s *dispatchPage) prepare(_ context.Context, doc kitvec.Pending[string]) ([]kitvec.PreparedChunk, error) {
	chunks := kitvec.Split(doc.Content, kitvec.SplitOptions{MaxRunes: splitMaxRunes, Overlap: splitOverlap})
	prepared := make([]kitvec.PreparedChunk, len(chunks))
	texts := make([]string, len(chunks))
	for i, chunk := range chunks {
		prepared[i] = kitvec.PreparedChunk{Index: chunk.Index, Text: chunk.Text}
		texts[i] = chunk.Text
	}
	s.prepared[doc.Doc] = preparedDocument{Pending: doc, texts: texts}
	return prepared, nil
}
