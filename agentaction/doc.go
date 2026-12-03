// Package agentaction holds the proposedaction executors the AI agent's
// propose templates create: CRM task activities and draft purchase orders.
// Each executor calls the module's existing *Tx store path inside the confirm
// transaction; provenance (via=ai_agent) comes from the confirm context.
package agentaction
