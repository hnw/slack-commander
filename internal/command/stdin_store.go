package command

import (
	"log"
	"slices"
	"sync"
)

// StdinLifecycle はstdin endpointの利用開始と終了をStoreへ通知する。
type StdinLifecycle interface {
	StdinReady(*InteractiveStdin, *Command)
	StdinClosed(*InteractiveStdin)
}

// StdinStore はconversationごとのactive stdin endpointを保持する。
type StdinStore struct {
	mu     sync.Mutex
	inputs map[ConversationID]stdinEntry
}

type stdinEntry struct {
	endpoint             *InteractiveStdin
	implicitReplyCommand *Command
}

func (r *ConversationRouter) ForwardChannelInput(source ConversationID, indexes []int, text string) []ConversationID {
	s := r.stdinStore
	if s == nil || len(indexes) == 0 || text == "" {
		return nil
	}
	// register は endpoint → store の順でロックするため、TrySend の前に store を解放する。
	targets := make(map[ConversationID]*InteractiveStdin)
	s.mu.Lock()
	for id, entry := range s.inputs {
		reply := entry.implicitReplyCommand
		if id != source && reply != nil && slices.Contains(indexes, reply.config.Index) {
			targets[id] = entry.endpoint
		}
	}
	s.mu.Unlock()

	var accepted []ConversationID
	for id, endpoint := range targets {
		if err := endpoint.TrySend(text); err != nil {
			log.Printf("[WARN] channel stdin thread=%s: %v", id.RootTimestamp, err)
			continue
		}
		accepted = append(accepted, id)
	}
	return accepted
}

// Lifecycle はconversationに紐づくendpoint lifecycleを返す。
func (s *StdinStore) Lifecycle(conversation ConversationID) StdinLifecycle {
	if conversation.ChannelID == "" || conversation.RootTimestamp == "" {
		return nil
	}
	return stdinLifecycle{store: s, conversation: conversation}
}

type stdinLifecycle struct {
	store        *StdinStore
	conversation ConversationID
}

func (l stdinLifecycle) StdinReady(endpoint *InteractiveStdin, implicitReplyCommand *Command) {
	l.store.register(l.conversation, endpoint, implicitReplyCommand)
}

func (l stdinLifecycle) StdinClosed(endpoint *InteractiveStdin) {
	l.store.unregister(l.conversation, endpoint)
}

func (s *StdinStore) register(conversation ConversationID, endpoint *InteractiveStdin, implicitReplyCommand *Command) {
	endpoint.mu.Lock()
	defer endpoint.mu.Unlock()
	if endpoint.closed {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inputs == nil {
		s.inputs = make(map[ConversationID]stdinEntry)
	}
	s.inputs[conversation] = stdinEntry{endpoint: endpoint, implicitReplyCommand: implicitReplyCommand}
}

func (s *StdinStore) lookup(conversation ConversationID) (stdinEntry, bool) {
	if s == nil {
		return stdinEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.inputs[conversation]
	return entry, ok
}

func (s *StdinStore) unregister(conversation ConversationID, endpoint *InteractiveStdin) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.inputs[conversation]; ok && entry.endpoint == endpoint {
		delete(s.inputs, conversation)
	}
}
