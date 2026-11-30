package applemusic

// wait blocks until no fetch runs.
func (s *Source) wait() {
	s.mu.Lock()
	done := s.inflight
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}
