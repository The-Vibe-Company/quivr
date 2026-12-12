package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/audit"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

const batchRefusalAuditBudget = 2 * time.Second

func publicIngestCommand(rawBytes []byte, checkSyntaxOnError bool) (content.Command, error) {
	c, err := decodeIngestCommand(rawBytes, checkSyntaxOnError)
	if err != nil {
		return content.Command{}, err
	}
	if connectors.IsConnectorKey(c.Key) {
		return content.Command{}, publicerr.ReservedIdempotencyKey
	}
	return c, nil
}

func batchEntry(ctx context.Context, index int, receipt content.Receipt, err error) (transport.BatchItem, int) {
	item := transport.BatchItem{Index: index}
	if err != nil {
		status, e := errorResponse(err, publicerr.ContentUnavailable)
		correlateError(ctx, &e)
		item.Error = &e
		return item, status
	}
	wire := receiptToTransport(receipt)
	item.Receipt = &wire
	return item, http.StatusAccepted
}

// handleIngestRecord accepts one record command after the strict dispatcher
// has matched POST /v0/records.
func (a *API) handleIngestRecord(w http.ResponseWriter, r *http.Request, scope corpus.Scope) {
	err := a.Content.Submit(scope, func(submit content.Submitter) error {
		payload, lease, ok := a.acquireIngestPayload(w, r, maxRequestBytes)
		if !ok {
			return nil
		}
		defer lease.Release()
		c, err := publicIngestCommand(payload, true)
		if err != nil {
			writeError(w, err, publicerr.ContentUnavailable)
			return nil
		}
		receipt, err := submit.Accept(r.Context(), c)
		if err != nil {
			writeError(w, err, publicerr.ContentUnavailable)
		} else {
			a.Commands.Accepted(telemetry.CommandRecord, 1)
			slog.InfoContext(r.Context(), "command accepted", "component", "api", "command", telemetry.CommandRecord, "request_id", w.Header().Get("X-Request-ID"), "receipt_id", receipt.ID, "record_id", receipt.RecordID)
			w.Header().Set("Location", "/v0/ingestion-receipts/"+receipt.ID)
			send(w, 202, receiptToTransport(receipt))
		}
		return nil
	})
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
	}
}

// auditBatchRefusal records one embedded batch refusal using at most budget of
// the batch's shared refusal-audit allowance. It returns budgetExhausted=true
// when the cleanup deadline expired rather than a non-budget storage error.
func (a *API) auditBatchRefusal(ctx context.Context, budget time.Duration, status int, code string) (budgetExhausted bool, err error) {
	if a.Audit == nil {
		return false, nil
	}
	event, ok := ctx.Value(auditEventKey{}).(audit.Event)
	if !ok {
		return false, nil
	}
	event.Action = refusalAuditAction(status, code, true)
	if event.Action == "" {
		return false, nil
	}
	event.Detail.Status = status
	event.Detail.ErrorCode = boundedAuditID(code)
	event.Outcome = "refused"
	work, cancel := lifecycle.CleanupContext(ctx, budget)
	defer cancel()
	if err := a.Audit.Append(work, &event); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(work.Err(), context.DeadlineExceeded) {
			return true, err
		}
		return false, err
	}
	audit.Log(work, event)
	return false, nil
}

// handleIngestBatch accepts POST /v0/records/batch.
func (a *API) handleIngestBatch(w http.ResponseWriter, r *http.Request, scope corpus.Scope) {
	err := a.Content.Batch(scope, func(submit content.Submitter) error {
		payload, lease, ok := a.acquireIngestPayload(w, r, maxBatchBytes)
		if !ok {
			return nil
		}
		defer lease.Release()
		// The envelope is bounded and rejected whole before any entry is attempted.
		var entries [maxBatchEntries][]byte
		rawItems, err := parseBatchEnvelope(payload, &entries)
		if err != nil {
			writeError(w, err, nil)
			return nil
		}
		result := transport.BatchResult{Items: make([]transport.BatchItem, 0, len(rawItems))}
		receipts, retryable := 0, 0
		batchCtx := r.Context()
		auditBudgetRemaining := batchRefusalAuditBudget
		commands := make([]content.Command, len(rawItems))
		refusals := make([]error, len(rawItems))
		for i, rawItem := range rawItems {
			if err := batchCtx.Err(); err != nil {
				refusals[i] = err
			} else if len(rawItem) > maxRequestBytes {
				refusals[i] = publicerr.EntryTooLarge
			} else {
				commands[i], refusals[i] = publicIngestCommand(rawItem, false)
			}
		}
		var accepted []content.AcceptanceResult
		for i, err := range refusals {
			var receipt content.Receipt
			if err == nil {
				if len(accepted) == 0 {
					// A transport refusal stays in order with the adjacent runs.
					end := i + 1
					for end < len(commands) && refusals[end] == nil {
						end++
					}
					accepted = submit.AcceptBatch(batchCtx, commands[i:end])
				}
				receipt, err = accepted[0].Receipt, accepted[0].Err
				accepted = accepted[1:]
			} else if canceled := batchCtx.Err(); canceled != nil {
				err = canceled
			}
			item, status := batchEntry(batchCtx, i, receipt, err)
			if item.Receipt != nil {
				receipts++
			} else {
				// Skip auditing for retryable deadline/availability failures and
				// bound all refusal audits to one shared 2-second budget.
				// Exhausting the audit budget never converts a refusal into StorageUnavailable.
				if a.Audit != nil &&
					!(status >= http.StatusInternalServerError && item.Error.Retryable) &&
					refusalAuditAction(status, item.Error.Code, true) != "" {
					if auditBudgetRemaining <= 0 {
						slog.WarnContext(batchCtx, "batch refusal audit budget exhausted",
							"request_id", w.Header().Get("X-Request-ID"), "entry_index", i,
							"refusal_code", item.Error.Code)
					} else {
						auditStart := time.Now()
						budgetExhausted, auditErr := a.auditBatchRefusal(batchCtx, auditBudgetRemaining, status, item.Error.Code)
						auditBudgetRemaining -= time.Since(auditStart)
						if auditErr != nil {
							if budgetExhausted {
								auditBudgetRemaining = 0
								slog.WarnContext(batchCtx, "batch refusal audit budget exhausted",
									"request_id", w.Header().Get("X-Request-ID"), "entry_index", i,
									"refusal_code", item.Error.Code, "error", auditErr)
							} else {
								slog.WarnContext(batchCtx, "batch refusal audit write failed",
									"request_id", w.Header().Get("X-Request-ID"), "entry_index", i,
									"refusal_code", item.Error.Code, "error", auditErr)
								_, failure := errorResponse(publicerr.StorageUnavailable, nil)
								correlateError(batchCtx, &failure)
								item.Error = &failure
							}
						}
					}
				}
				if item.Error.Retryable {
					retryable++
				}
			}
			result.Items = append(result.Items, item)
		}
		a.Commands.Accepted(telemetry.CommandBatchEntry, receipts)
		slog.InfoContext(batchCtx, "ingestion batch", "request_id", w.Header().Get("X-Request-ID"), "entries", len(commands), "receipts", receipts, "rejected", len(commands)-receipts, "retryable", retryable)
		send(w, 200, result)
		return nil
	})
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
	}
}

// handleWithdrawRecord accepts POST /v0/records/withdrawals.
func (a *API) handleWithdrawRecord(w http.ResponseWriter, r *http.Request, scope corpus.Scope) {
	receipt, err := a.Content.Withdraw(r.Context(), scope, content.Withdrawal{}, func() (content.Withdrawal, error) {
		raw, ok := decodeRequest(w, r, a.schemas["WithdrawalCommand"])
		if !ok {
			return content.Withdrawal{}, errResponseWritten
		}
		fields := raw.(map[string]any)
		source := fields["source"].(map[string]any)
		reason, _ := fields["reason"].(string)
		wire := transport.WithdrawalCommand{
			IdempotencyKey: fields["idempotency_key"].(string),
			Source: transport.SourceIdentity{
				CorpusId:  source["corpus_id"].(string),
				Namespace: source["namespace"].(string),
				RecordKey: source["record_key"].(string),
			},
			Reason: optionalString(reason),
		}
		if connectors.IsConnectorKey(wire.IdempotencyKey) {
			writeError(w, publicerr.ReservedIdempotencyKey, nil)
			return content.Withdrawal{}, errResponseWritten
		}

		return withdrawalFromTransport(wire), nil
	})
	if errors.Is(err, errResponseWritten) {
		return
	}
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
	} else {
		a.Commands.Accepted(telemetry.CommandWithdrawal, 1)
		slog.InfoContext(r.Context(), "command accepted", "component", "api", "command", telemetry.CommandWithdrawal, "request_id", w.Header().Get("X-Request-ID"), "receipt_id", receipt.ID, "record_id", receipt.RecordID)
		w.Header().Set("Location", "/v0/ingestion-receipts/"+receipt.ID)
		send(w, 202, receiptToTransport(receipt))
	}
}

func (a *API) handleGetReceipt(w http.ResponseWriter, r *http.Request, scope corpus.Scope, receiptID string) {
	receipt, err := a.Content.Receipt(r.Context(), scope, receiptID)
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
	} else {
		send(w, 200, receiptToTransport(receipt))
	}
}

func (a *API) handleGetRecord(w http.ResponseWriter, r *http.Request, scope corpus.Scope, recordID string) {
	record, err := a.Content.Record(r.Context(), scope, recordID)
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
	} else {
		send(w, 200, recordToTransport(record))
	}
}

func (a *API) handleGetVersion(w http.ResponseWriter, r *http.Request, scope corpus.Scope, recordID, versionID string) {
	version, err := a.Content.Version(r.Context(), scope, recordID, versionID)
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	wire, err := versionToTransport(version)
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	send(w, 200, wire)
}
