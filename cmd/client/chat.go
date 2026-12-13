package main

import "fmt"

// Side-chat replies (owner addition 2026-12-13): answer a maestro
// chat.open with exactly one of chat-opened / chat-unavailable.
// Silence is not an answer; unavailable carries the reason code on
// record and the agent works in the current wake turn as fallback.

func (c *cliEnv) cmdChatOpened(args []string) error {
	fs := c.flags("chat-opened")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	topic := fs.String("topic", "", "the chat.open topic being answered")
	taskID := fs.String("task", "", "task id from the chat.open, if any")
	chatTitle := fs.String("chat-title", "", "opened chat title, if the surface exposes it")
	chatID := fs.String("chat-id", "", "opened chat id, if the surface exposes it")
	key := fs.String("idempotency-key", "", "retry-safe idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *topic == "" {
		return fmt.Errorf("--topic is required")
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	result, err := cl.ReplyChatOpened(c.ctx, *topic, *taskID, *chatTitle, *chatID, *key)
	if err != nil {
		return err
	}
	c.printSendResult(result)
	return nil
}

func (c *cliEnv) cmdChatUnavailable(args []string) error {
	fs := c.flags("chat-unavailable")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	topic := fs.String("topic", "", "the chat.open topic being answered")
	taskID := fs.String("task", "", "task id from the chat.open, if any")
	reason := fs.String("reason", "", "no_side_chat_tool|owner_must_open|other")
	detail := fs.String("detail", "", "what happened (required for --reason other)")
	key := fs.String("idempotency-key", "", "retry-safe idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *topic == "" || *reason == "" {
		return fmt.Errorf("--topic and --reason are required")
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	result, err := cl.ReplyChatUnavailable(c.ctx, *topic, *taskID, *reason, *detail, *key)
	if err != nil {
		return err
	}
	c.printSendResult(result)
	return nil
}
