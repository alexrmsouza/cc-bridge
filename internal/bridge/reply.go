package bridge

// withReplyInstruction tells the session how to answer so the reply can be
// matched to this message.
func withReplyInstruction(text, id string) string {
	return text + "\n\n[cc-bridge] message_id: " + id + "\n" +
		"Reply with SendMessage to this message's sender address. The first line of the reply must be exactly:\n" +
		"cc-bridge-reply:" + id
}
