package dashdoc

import (
	"errors"
	"sync"
)

const maxUndoDepth = 100

// Selection identifies the currently selected item in an editor session.
type Selection struct {
	Kind    string `json:"kind,omitempty"` // "" | "card" | "section" | "dock" | "view"
	View    string `json:"view,omitempty"`
	Band    string `json:"band,omitempty"` // "" | "header" | "footer" | "dock"
	Section int    `json:"section"`
	Dock    int    `json:"dock"`
	Index   int    `json:"index"`
	ID      string `json:"id,omitempty"`
}

type undoEntry struct {
	doc      *Doc
	mergeKey string
}

// EditorSession holds a working copy of a Doc with whole-document undo/redo stacks and merge-key
// coalescing so consecutive typing/drag edits collapse into one undo step. Safe for concurrent use.
type EditorSession struct {
	mu        sync.Mutex
	initial   *Doc
	baseRev   string
	current   *Doc
	undoStack []undoEntry
	redoStack []*Doc
	selection Selection
}

// NewEditorSession creates an editing session starting from doc.
func NewEditorSession(doc *Doc) *EditorSession {
	return &EditorSession{
		initial: doc,
		baseRev: doc.Rev(),
		current: doc,
	}
}

func (s *EditorSession) Initial() *Doc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initial
}

func (s *EditorSession) BaseRev() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.baseRev
}

func (s *EditorSession) Doc() *Doc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *EditorSession) Changed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.undoStack) > 0
}

func (s *EditorSession) CanUndo() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.undoStack) > 0
}

func (s *EditorSession) CanRedo() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.redoStack) > 0
}

func (s *EditorSession) Selection() Selection {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selection
}

func (s *EditorSession) Select(sel Selection) {
	s.mu.Lock()
	s.selection = sel
	s.mu.Unlock()
}

// Apply installs next as the working copy. If mergeKey is non-empty and matches the top undo
// entry's mergeKey, the prior snapshot is kept so consecutive edits coalesce into one undo step.
func (s *EditorSession) Apply(next *Doc, mergeKey string) error {
	if next == nil {
		return errors.New("nil document")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyLocked(next, mergeKey)
}

func (s *EditorSession) applyLocked(next *Doc, mergeKey string) error {
	if next.Rev() == s.current.Rev() {
		return nil
	}
	if mergeKey != "" && len(s.undoStack) > 0 && s.undoStack[len(s.undoStack)-1].mergeKey == mergeKey {
		s.current = next
		s.redoStack = nil
		return nil
	}
	if len(s.undoStack) >= maxUndoDepth {
		s.undoStack = s.undoStack[1:]
	}
	s.undoStack = append(s.undoStack, undoEntry{doc: s.current, mergeKey: mergeKey})
	s.current = next
	s.redoStack = nil
	return nil
}

// ApplyOp runs a named op against the working copy and pushes it onto the undo stack.
// If the op fails validation, the working copy is left unchanged.
func (s *EditorSession) ApplyOp(op string, params map[string]any, mergeKey string) (*Doc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := ApplyOp(s.current, op, params)
	if err != nil {
		return nil, err
	}
	if err := s.applyLocked(next, mergeKey); err != nil {
		return nil, err
	}
	return next, nil
}

// Undo reverts the last edit step and clears selection.
func (s *EditorSession) Undo() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.undoStack) == 0 {
		return false
	}
	top := s.undoStack[len(s.undoStack)-1]
	s.undoStack = s.undoStack[:len(s.undoStack)-1]
	s.redoStack = append(s.redoStack, s.current)
	s.current = top.doc
	s.selection = Selection{}
	return true
}

// Redo re-applies the last undone step and clears selection.
func (s *EditorSession) Redo() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.redoStack) == 0 {
		return false
	}
	top := s.redoStack[len(s.redoStack)-1]
	s.redoStack = s.redoStack[:len(s.redoStack)-1]
	s.undoStack = append(s.undoStack, undoEntry{doc: s.current})
	s.current = top
	s.selection = Selection{}
	return true
}

// Discard resets the working copy to the document as it was when the session started.
func (s *EditorSession) Discard() {
	s.mu.Lock()
	s.current = s.initial
	s.undoStack = nil
	s.redoStack = nil
	s.selection = Selection{}
	s.mu.Unlock()
}
