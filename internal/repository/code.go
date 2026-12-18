package repository

import (
	"context"
	"log"
	"net/http"
	"time"
)

func (s Store) removeCodeRepository(w http.ResponseWriter, r *http.Request, agent AgentClient) {
	run, ok := s.findRun(w, r)
	if !ok {
		return
	}
	if run.Mode != "code" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Only cloned repository data can be removed here."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 80*time.Second)
	defer cancel()
	lockCtx, cancelLock := context.WithTimeout(ctx, 3*time.Second)
	conn, err := s.lock(lockCtx, codeLock(run.Repository))
	cancelLock()
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "This repository is busy. Try Remove repo again shortly."})
		return
	}
	defer unlock(conn, codeLock(run.Repository))

	// Mark the whole repository unavailable before deleting external storage.
	// A failure leaves the same runs available for a repeat removal request.
	result, err := conn.Exec(ctx, `UPDATE repository_runs SET status='removing'
		WHERE repository=$1 AND mode='code' AND EXISTS (
			SELECT 1 FROM repository_runs WHERE id=$2 AND mode='code'
		)`, run.Repository, run.ID)
	if err == nil && result.RowsAffected() > 0 {
		_, err = agent.Call(ctx, "/code/remove", map[string]string{"repository": run.Repository})
		if err == nil {
			_, err = conn.Exec(ctx, `DELETE FROM repository_runs WHERE repository=$1 AND mode='code' AND status='removing'`, run.Repository)
		}
	}
	if err != nil {
		log.Printf("remove code repository %s: %v", run.Repository, err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Removal could not finish. Use Remove repo to retry."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"repository": run.Repository, "status": "removed"})
}
