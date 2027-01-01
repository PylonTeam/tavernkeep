package main

import (
	"log"
	"time"

	"github.com/gin-gonic/gin"
)

// Keep actor and result, never commands, chat, inventory contents or raw files.
func (a *webAuth) audit(c *gin.Context, id, action string) {
	result := "accepted"
	code := c.Writer.Status()
	if code < 200 || code >= 300 {
		result = "failed"
	}
	actor := c.GetString("webAdmin")
	log.Printf("admin=%s server=%s action=%s status=%d", actor, id, action, code)
	if _, err := a.db.Exec("INSERT INTO admin_events(at,actor,action,target,result) VALUES(?,?,?,?,?)", time.Now().UnixMilli(), actor, action, id, result); err != nil {
		log.Printf("save admin event: %v", err)
	}
}
