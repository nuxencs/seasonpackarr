// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/nuxencs/seasonpackarr/internal/config"
	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/inventory"
	"github.com/nuxencs/seasonpackarr/internal/logger"
	"github.com/nuxencs/seasonpackarr/internal/seasonpack"
	"github.com/nuxencs/seasonpackarr/internal/torrents"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
)

// webhookHandler serves the candidate check, the match, and the import. It
// owns the payload, the response, and the notification of a request. The
// season pack processor owns the stages.
type webhookHandler struct {
	log       zerolog.Logger
	cfg       config.Provider
	inv       *inventory.Store
	processor *seasonpack.Processor
	noti      *notifier
}

// webhookRequest is the payload of the three webhook endpoints.
type webhookRequest struct {
	Name       string
	Torrent    json.RawMessage
	ClientName string
}

func newWebhookHandler(log logger.Logger, cfg config.Provider, inv *inventory.Store, processor *seasonpack.Processor, noti *notifier) *webhookHandler {
	return &webhookHandler{
		// The handler lines have the module of the stage lines, so one log filter shows a request.
		log:       log.With().Str("module", "processor").Logger(),
		cfg:       cfg,
		inv:       inv,
		processor: processor,
		noti:      noti,
	}
}

func (h *webhookHandler) Routes(r *gin.RouterGroup) {
	r.POST("/candidate", h.candidate)
	r.POST("/match", h.match)
	r.POST("/import", h.importPack)
}

func (h *webhookHandler) candidate(c *gin.Context) {
	h.log.Info().Msg("starting season pack candidate check")

	// The candidate check sends no notifications.
	req, log, outcome := h.decodeRequest(c)
	if outcome.Err != nil {
		abortWithError(c, outcome)
		return
	}

	ctx := c.Request.Context()
	client, outcome := h.connect(ctx, req.ClientName)
	if outcome.Err == nil {
		outcome = h.processor.Candidate(ctx, client, req.Name)
	}
	if outcome.Err != nil {
		if outcome.Class() == seasonpack.Rejected {
			log.Info().Err(outcome.Err).Msg("season pack candidate rejected")
		} else {
			log.Error().Err(outcome.Err).Msg("error checking season pack candidate")
		}
		abortWithError(c, outcome)
		return
	}

	log.Info().Msg("season pack candidate matched client releases")
	c.String(outcome.Status.Code(), outcome.Status.String())
}

func (h *webhookHandler) match(c *gin.Context) {
	h.log.Info().Msg("starting season pack match check")

	req, log, outcome := h.decodeRequest(c)
	if outcome.Err != nil {
		h.noti.send(log, outcome.Status, req.notification("Match", outcome.Err))
		abortWithError(c, outcome)
		return
	}

	ctx := c.Request.Context()
	client, torrentBytes, outcome := h.connectAndDecodeTorrent(ctx, req)
	if outcome.Err == nil {
		outcome = h.processor.Match(ctx, client, req.Name, seasonpack.TorrentBytes(torrentBytes))
	}
	if outcome.Err != nil {
		h.noti.send(log, outcome.Status, req.notification("Match", outcome.Err))
		if outcome.Class() == seasonpack.Rejected {
			log.Info().Err(outcome.Err).Msg("season pack rejected")
		} else {
			log.Error().Err(outcome.Err).Msg("error matching season pack")
		}
		abortWithError(c, outcome)
		return
	}

	// The import sends the success notification, so an accepted pack notifies once.
	log.Info().Msg("successfully matched season pack to episodes in client")
	c.String(outcome.Status.Code(), outcome.Status.String())
}

func (h *webhookHandler) importPack(c *gin.Context) {
	h.log.Info().Msg("starting season pack import")

	req, log, outcome := h.decodeRequest(c)
	if outcome.Err != nil {
		h.noti.send(log, outcome.Status, req.notification("Import", outcome.Err))
		abortWithError(c, outcome)
		return
	}

	ctx := c.Request.Context()
	client, torrentBytes, outcome := h.connectAndDecodeTorrent(ctx, req)
	if outcome.Err == nil {
		outcome = h.processor.Import(ctx, client, req.Name, torrentBytes)
	}
	h.noti.send(log, outcome.Status, req.notification("Import", outcome.Err))
	if outcome.Err != nil {
		log.Error().Err(outcome.Err).Msg("error importing season pack")
		abortWithError(c, outcome)
		return
	}

	log.Info().Msg("successfully hardlinked episodes and imported the season pack")
	c.String(outcome.Status.Code(), outcome.Status.String())
}

// decodeRequest reads the payload and returns it with the logger of the
// request. An empty client name becomes "default". A payload that it cannot
// decode gives an outcome with status 470, an empty request, and the handler
// logger. A payload with an unknown key, for example a misspelled clientname,
// gives status 470 and a request with only the release name, so the request
// never goes to the client "default" by mistake.
func (h *webhookHandler) decodeRequest(c *gin.Context) (webhookRequest, zerolog.Logger, seasonpack.Outcome) {
	req, unknown, err := decodeWebhookBody(c.Request.Body)
	if err != nil {
		h.log.Error().Err(err).Msgf("%s", domain.StatusDecodingError)
		return webhookRequest{}, h.log, seasonpack.Outcome{Status: domain.StatusDecodingError, Err: err}
	}
	if err := unknownKeysError(unknown); err != nil {
		log := h.log.With().Str("release", req.Name).Logger()
		log.Error().Err(err).Msgf("%s", domain.StatusDecodingError)
		return webhookRequest{Name: req.Name}, log, seasonpack.Outcome{Status: domain.StatusDecodingError, Err: err}
	}
	if len(req.ClientName) == 0 {
		req.ClientName = "default"
		h.log.Info().Msg("no clientname defined. trying to use default client")
	}
	log := h.log.With().Str("release", req.Name).Str("clientname", req.ClientName).Logger()
	return req, log, seasonpack.Outcome{}
}

// decodeWebhookBody streams the first JSON value from r in a single pass so
// large torrent payloads are not scanned three times and any trailing bytes
// after the object are never buffered.
func decodeWebhookBody(r io.Reader) (webhookRequest, []string, error) {
	dec := jsontext.NewDecoder(r, jsontext.AllowDuplicateNames(true))
	tok, err := dec.ReadToken()
	if err != nil {
		return webhookRequest{}, nil, err
	}
	if tok.Kind() == 'n' {
		return webhookRequest{}, nil, nil
	}
	if tok.Kind() != '{' {
		return webhookRequest{}, nil, fmt.Errorf("cannot decode webhook request: expected JSON object, got %s", tok.Kind())
	}

	var (
		req     webhookRequest
		unknown []string
	)
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return webhookRequest{}, nil, err
		}
		key := keyTok.String()
		switch {
		case strings.EqualFold(key, "name"):
			val, err := decodeJSONStringOrNull(dec, "name")
			if err != nil {
				return webhookRequest{}, nil, err
			}
			if val.set {
				req.Name = val.value
			}
		case strings.EqualFold(key, "clientname"):
			val, err := decodeJSONStringOrNull(dec, "clientname")
			if err != nil {
				return webhookRequest{}, nil, err
			}
			if val.set {
				req.ClientName = val.value
			}
		case strings.EqualFold(key, "torrent"):
			raw, err := dec.ReadValue()
			if err != nil {
				return webhookRequest{}, nil, err
			}
			req.Torrent = bytes.Clone(raw)
		default:
			unknown = append(unknown, strconv.Quote(key))
			if err := dec.SkipValue(); err != nil {
				return webhookRequest{}, nil, err
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return webhookRequest{}, nil, err
	}
	return req, unknown, nil
}

type optionalJSONString struct {
	value string
	set   bool
}

func decodeJSONStringOrNull(dec *jsontext.Decoder, field string) (optionalJSONString, error) {
	tok, err := dec.ReadToken()
	if err != nil {
		return optionalJSONString{}, err
	}
	switch tok.Kind() {
	case 'n':
		return optionalJSONString{}, nil
	case '"':
		return optionalJSONString{value: tok.String(), set: true}, nil
	default:
		return optionalJSONString{}, fmt.Errorf("cannot decode field %q: expected string, got %s", field, tok.Kind())
	}
}

// unknownKeysError names each quoted unknown key of the payload.
// It names only keys, never a value.
func unknownKeysError(unknown []string) error {
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	unknown = slices.Compact(unknown)
	noun := "key"
	if len(unknown) > 1 {
		noun = "keys"
	}
	return fmt.Errorf("unknown request %s %s; the accepted keys are name, torrent, and clientname", noun, strings.Join(unknown, ", "))
}

func (req webhookRequest) notification(action string, err error) domain.NotificationPayload {
	return domain.NotificationPayload{
		ReleaseName: req.Name,
		Client:      req.ClientName,
		Action:      action,
		Error:       err,
	}
}

// connect returns the handle of the client for one request, so a config reload
// during the request cannot switch the adapter between the read and the
// import. The outcome has status 472 for a client that the config does not
// have, and status 471 for a client that cannot connect.
func (h *webhookHandler) connect(ctx context.Context, clientName string) (*inventory.Client, seasonpack.Outcome) {
	client, err := h.inv.Client(ctx, clientName, h.cfg.Snapshot())
	switch {
	case errors.Is(err, inventory.ErrUnknownClient):
		return nil, seasonpack.Outcome{Status: domain.StatusClientNotFound, Err: domain.StatusClientNotFound.Error()}
	case err != nil:
		return nil, seasonpack.Outcome{Status: domain.StatusGetClientError, Err: fmt.Errorf("%s: %w", domain.StatusGetClientError, err)}
	}
	return client, seasonpack.Outcome{}
}

// connectAndDecodeTorrent connects the client, then decodes the torrent
// payload of the match and the import. Both come before the processor call, so
// a bad request costs no client read. An empty payload stays empty: the
// processor gives it status 467.
func (h *webhookHandler) connectAndDecodeTorrent(ctx context.Context, req webhookRequest) (*inventory.Client, []byte, seasonpack.Outcome) {
	client, outcome := h.connect(ctx, req.ClientName)
	if outcome.Err != nil || len(req.Torrent) == 0 {
		return client, nil, outcome
	}
	torrentBytes, err := torrents.DecodeTorrentBytes(req.Torrent)
	if err != nil {
		return nil, nil, seasonpack.Outcome{
			Status: domain.StatusDecodeTorrentBytesError,
			Err:    fmt.Errorf("%s: %w", domain.StatusDecodeTorrentBytesError, err),
		}
	}
	return client, torrentBytes, seasonpack.Outcome{}
}

func abortWithError(c *gin.Context, outcome seasonpack.Outcome) {
	c.AbortWithStatusJSON(outcome.Status.Code(), gin.H{
		"statusCode": outcome.Status.Code(),
		"error":      outcome.Err.Error(),
	})
}
