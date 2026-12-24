package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/chat"
	"github.com/haoyiyin/basjoo/internal/llm"
	"github.com/haoyiyin/basjoo/internal/models"
)

// Stream watchdog timings (package vars so tests in package api can shorten
// them without changing the production defaults).
var (
	chatStreamFirstTokenTimeout = 15 * time.Second
	chatStreamMaxDuration       = 300 * time.Second
)

func chatStreamWriteEvent(w http.ResponseWriter, flusher http.Flusher, event string, payload any) bool {
	encoded, err := json.Marshal(payload)
	if err != nil {
		encoded = []byte(`{}`)
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encoded); err != nil {
		return false
	}
	if flusher != nil {
		flusher.Flush()
	}
	return true
}

func chatStreamWriteRaw(w http.ResponseWriter, flusher http.Flusher, text string) bool {
	if _, err := fmt.Fprint(w, text); err != nil {
		return false
	}
	if flusher != nil {
		flusher.Flush()
	}
	return true
}

func chatStreamErrorCode(status int, detail string) string {
	switch status {
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusTooManyRequests:
		return "RATE_LIMITED"
	case http.StatusGone:
		return "AGENT_DELETED"
	case http.StatusForbidden:
		switch detail {
		case "Widget origin not allowed":
			return "ORIGIN_NOT_ALLOWED"
		case "Agent is paused":
			return "AGENT_PAUSED"
		case chat.IdentityMismatch:
			return chat.IdentityMismatch
		default:
			return "FORBIDDEN"
		}
	case http.StatusBadRequest:
		if detail == "Agent has no LLM API key configured" {
			return "API_KEY_MISSING"
		}
		return "BAD_REQUEST"
	default:
		return "CHAT_ERROR"
	}
}

func chatStreamSafeErrorMessage(code string) string {
	switch code {
	case "NOT_FOUND":
		return "Requested resource was not found"
	case "RATE_LIMITED":
		return "Rate limit exceeded"
	case "ORIGIN_NOT_ALLOWED":
		return "Widget origin not allowed"
	case chat.IdentityMismatch:
		return "Your identity could not be verified. Refresh the page or sign in again."
	case "FORBIDDEN":
		return "Request was denied"
	case "AGENT_PAUSED":
		return "This assistant is paused"
	case "AGENT_DELETED":
		return "This assistant is no longer available"
	case "BAD_REQUEST":
		return "Invalid chat request"
	case "API_KEY_MISSING":
		return "Configure an LLM API key before chatting"
	case "PERSISTENCE_ERROR":
		return "Failed to save streamed chat response"
	case "CHAT_ERROR":
		return "Chat stream failed"
	case "STREAM_TIMEOUT":
		return "Chat stream timed out"
	default:
		return "Chat stream failed"
	}
}

func (s *Server) chatStreamEmitError(w http.ResponseWriter, flusher http.Flusher, status int, detail string) {
	code := chatStreamErrorCode(status, detail)
	chatStreamWriteEvent(w, flusher, "error", map[string]any{
		"error": chatStreamSafeErrorMessage(code),
		"code":  code,
	})
}

func (s *Server) chatHandleStream(w http.ResponseWriter, r *http.Request, deps ChatDeps) {
	req, ok := s.chatDecodeChatRequest(w, r)
	if !ok {
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	ctx := r.Context()

	prepared, httpErr := s.chatPrepare(ctx, deps, req, r)
	if httpErr != nil {
		s.chatStreamEmitError(w, flusher, httpErr.Status, httpErr.Detail)
		return
	}
	session := prepared.Session
	sessionPublicID := session.SessionID

	switch prepared.Mode {
	case chatModeRateLimited:
		chatStreamWriteEvent(w, flusher, "sources", map[string]any{"sources": []any{}})
		chatStreamWriteEvent(w, flusher, "content", map[string]any{"content": prepared.RateReply})
		chatStreamWriteEvent(w, flusher, "done", map[string]any{
			"message_id": nil,
			"session_id": sessionPublicID,
			"usage":      nil,
			"taken_over": false,
			"mode":       chatModeRateLimited,
		})
		return

	case chatModeScripted:
		assistant, _, err := s.chatPersistTurn(ctx, chatPersistInput{
			Session:    session,
			Agent:      prepared.Agent,
			Request:    req,
			Reply:      prepared.Reply,
			Sources:    []chatSource{},
			AnswerMode: chatModeScripted,
			MatchedBy:  prepared.MatchedBy,
		})
		if err != nil {
			s.chatStreamEmitError(w, flusher, http.StatusInternalServerError, "Internal server error")
			return
		}
		s.chatPublishTurn(session, req.Message, &prepared.Reply)
		chatStreamWriteEvent(w, flusher, "sources", map[string]any{"sources": []any{}})
		chatStreamWriteEvent(w, flusher, "content", map[string]any{"content": prepared.Reply})
		chatStreamWriteEvent(w, flusher, "done", map[string]any{
			"message_id": assistant.ID,
			"session_id": sessionPublicID,
			"usage":      nil,
			"taken_over": false,
			"mode":       chatModeScripted,
			"matched_by": prepared.MatchedBy,
		})
		return

	case "no_answer":
		modeValue := chat.SessionMode(session)
		reason := prepared.NoAnswer
		awayCopy := ""
		if reason == chat.AfterHours {
			awayCopy = prepared.AwayMessage
		}
		if err := s.chatHandleNoAnswer(ctx, session, req); err != nil {
			s.chatStreamEmitError(w, flusher, http.StatusInternalServerError, "Internal server error")
			return
		}
		chatStreamWriteEvent(w, flusher, "sources", map[string]any{"sources": []any{}})
		if awayCopy != "" {
			chatStreamWriteEvent(w, flusher, "content", map[string]any{"content": awayCopy})
		}
		chatStreamWriteEvent(w, flusher, "done", map[string]any{
			"message_id":       nil,
			"session_id":       sessionPublicID,
			"usage":            nil,
			"taken_over":       reason != chat.AfterHours,
			"mode":             modeValue,
			"no_answer_reason": reason,
		})
		return
	}

	// LLM streaming phase.
	chatStreamWriteEvent(w, flusher, "sources", map[string]any{"sources": chatSourcesPayload(prepared.Sources)})

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	temperature := prepared.Temperature
	maxTokens := prepared.MaxTokens
	ch, streamErr := prepared.LLM.StreamChatCompletion(streamCtx, llm.ChatOptions{
		Messages:    prepared.Messages,
		Temperature: &temperature,
		MaxTokens:   &maxTokens,
		Stream:      true,
	})
	if streamErr != nil {
		log.Printf("LLM streaming failed: %v", streamErr)
		turn := s.chatFailureScriptedTurn(ctx, deps, prepared.Agent, req.Message, models.DefaultRestrictedReply)
		chatStreamWriteEvent(w, flusher, "content", map[string]any{"content": turn.Reply})
		chatStreamWriteEvent(w, flusher, "done", map[string]any{
			"message_id": nil,
			"session_id": sessionPublicID,
			"usage":      nil,
			"taken_over": false,
			"mode":       turn.Mode,
			"matched_by": turn.MatchedBy,
		})
		return
	}

	replyParts := make([]string, 0)
	contentStarted := false
	thinkingStarted := false
	thinkingDone := false
	var usage *llm.Usage
	streamFailed := false

	for {
		if time.Since(start) > chatStreamMaxDuration {
			log.Printf("Stream timeout after %.0fs", time.Since(start).Seconds())
			cancel()
			turn := s.chatFailureScriptedTurn(ctx, deps, prepared.Agent, req.Message, models.DefaultRestrictedReply)
			chatStreamWriteEvent(w, flusher, "content", map[string]any{"content": turn.Reply})
			chatStreamWriteEvent(w, flusher, "done", map[string]any{
				"message_id": nil,
				"session_id": sessionPublicID,
				"usage":      nil,
				"taken_over": false,
				"mode":       turn.Mode,
				"matched_by": turn.MatchedBy,
			})
			return
		}

		timer := time.NewTimer(chatStreamFirstTokenTimeout)
		select {
		case <-ctx.Done():
			timer.Stop()
			cancel()
			return
		case <-timer.C:
			// Keepalive only: the provider read is not cancelled.
			chatStreamWriteRaw(w, flusher, ": keepalive\n\n")
			thinkingStarted = true
			chatStreamWriteEvent(w, flusher, "thinking", map[string]any{
				"elapsed": int(time.Since(start).Seconds()),
			})
			continue
		case event, ok := <-ch:
			timer.Stop()
			if !ok {
				goto streamDone
			}
			switch event.Type {
			case "thinking":
				thinkingStarted = true
				chatStreamWriteEvent(w, flusher, "thinking", map[string]any{
					"elapsed": int(event.Elapsed),
					"content": event.Content,
				})
			case "thinking_done":
				thinkingDone = true
				chatStreamWriteEvent(w, flusher, "thinking_done", map[string]any{})
			case "content":
				chunk := event.Content
				replyParts = append(replyParts, chunk)
				if !contentStarted && strings.TrimSpace(chunk) != "" {
					contentStarted = true
					if thinkingStarted && !thinkingDone {
						thinkingDone = true
						chatStreamWriteEvent(w, flusher, "thinking_done", map[string]any{})
					}
				}
				if !chatStreamWriteEvent(w, flusher, "content", map[string]any{"content": chunk}) {
					cancel()
					return
				}
			case "error":
				if event.Err != nil {
					log.Printf("LLM streaming failed: %v", event.Err)
				} else {
					log.Printf("LLM streaming failed")
				}
				streamFailed = true
			case "done":
				usage = event.Usage
				goto streamDone
			}
			if streamFailed {
				goto streamDone
			}
			if ctx.Err() != nil {
				cancel()
				return
			}
		}
	}

streamDone:
	cancel()
	if streamFailed {
		turn := s.chatFailureScriptedTurn(ctx, deps, prepared.Agent, req.Message, models.DefaultRestrictedReply)
		chatStreamWriteEvent(w, flusher, "content", map[string]any{"content": turn.Reply})
		chatStreamWriteEvent(w, flusher, "done", map[string]any{
			"message_id": nil,
			"session_id": sessionPublicID,
			"usage":      nil,
			"taken_over": false,
			"mode":       turn.Mode,
			"matched_by": turn.MatchedBy,
		})
		return
	}

	reply := chatReplaceSourcePlaceholders(strings.Join(replyParts, ""), prepared.Sources)
	var emptyTurn *chatScriptedResult
	if strings.TrimSpace(reply) == "" {
		log.Printf("LLM returned empty stream response for session %s", sessionPublicID)
		turn := s.chatFailureScriptedTurn(ctx, deps, prepared.Agent, req.Message, models.DefaultEmptyAnswerReply)
		emptyTurn = &turn
		reply = turn.Reply
		chatStreamWriteEvent(w, flusher, "content", map[string]any{"content": reply})
	}
	finalUsage := chatUsageFromLLM(usage)
	if finalUsage == nil {
		finalUsage = chatBuildUsage(prepared.Messages, reply)
	}
	answerMode := chatModeAI
	var matchedBy *string
	if emptyTurn != nil {
		answerMode = emptyTurn.Mode
		matchedBy = emptyTurn.MatchedBy
	}

	sessionObj, findErr := s.ResolveAdminChatSession(ctx, session.ID)
	if findErr != nil || sessionObj == nil {
		log.Printf("Session %s not found for persistence", session.ID)
		chatStreamWriteEvent(w, flusher, "error", map[string]any{
			"error": chatStreamSafeErrorMessage("PERSISTENCE_ERROR"),
			"code":  "PERSISTENCE_ERROR",
		})
		return
	}
	assistant, persistedSession, err := s.chatPersistTurn(ctx, chatPersistInput{
		Session:    sessionObj,
		Agent:      prepared.Agent,
		Request:    req,
		Reply:      reply,
		Sources:    prepared.Sources,
		Usage:      finalUsage,
		KBScores:   prepared.KBScores,
		QAScores:   prepared.QAScores,
		AnswerMode: answerMode,
		MatchedBy:  matchedBy,
	})
	if err != nil || assistant == nil {
		if err != nil {
			log.Printf("Failed to persist streamed chat response: %v", err)
		}
		chatStreamWriteEvent(w, flusher, "error", map[string]any{
			"error": chatStreamSafeErrorMessage("PERSISTENCE_ERROR"),
			"code":  "PERSISTENCE_ERROR",
		})
		return
	}
	if persistedSession != nil {
		session = persistedSession
	}
	s.chatPublishTurn(session, req.Message, &reply)
	chatStreamWriteEvent(w, flusher, "done", map[string]any{
		"message_id": assistant.ID,
		"session_id": sessionPublicID,
		"usage":      finalUsage,
		"taken_over": false,
		"mode":       answerMode,
		"matched_by": matchedBy,
	})
}
