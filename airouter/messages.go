package airouter

import (
	"strings"

	"github.com/Skookum-Infotech/go-rag/rag"
)

// roleUser is the chat role of every router message; assistant text never reaches the router.
const roleUser = "user"

// maxPriorUserTurns is how many previous user turns the router sees.
const maxPriorUserTurns = 2

// Messages builds the router chat input: up to the last 2 prior user turns, then the question, all as user messages.
// The system prompt is not included; the caller passes it separately.
func Messages(question string, priorUserTurns []string) []rag.Message {
	turns := make([]string, 0, len(priorUserTurns))
	for _, t := range priorUserTurns {
		if strings.TrimSpace(t) != "" {
			turns = append(turns, t)
		}
	}
	if len(turns) > maxPriorUserTurns {
		turns = turns[len(turns)-maxPriorUserTurns:]
	}
	out := make([]rag.Message, 0, len(turns)+1)
	for _, t := range turns {
		out = append(out, rag.Message{Role: roleUser, Content: t})
	}
	return append(out, rag.Message{Role: roleUser, Content: question})
}
