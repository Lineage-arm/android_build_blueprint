// Copyright 2026 The Android Open Source Project
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package blueprint

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/google/blueprint/uniquelist"
)

// moduleActionStore keeps build definitions on disk between analysis and Ninja
// emission. Rules, variables and order-only lists are referenced by index so
// the final writer can resolve package names and deduplicate dependencies.
type moduleActionStore struct {
	file  *os.File
	mu    sync.Mutex
	out   *bufio.Writer
	end   int64
	buf   []byte
	rules actionReferences[storedRule]
	vars  actionReferences[Variable]
	order actionReferences[uniquelist.UniqueList[string]]
}

type storedRule struct {
	rule Rule
	def  *ruleDef
}

type actionReferences[T comparable] struct {
	indexes map[T]uint64
	values  []T
}

func (r *actionReferences[T]) index(value T) uint64 {
	if r.indexes == nil {
		r.indexes = make(map[T]uint64)
	}
	if index, ok := r.indexes[value]; ok {
		return index
	}
	index := uint64(len(r.values))
	r.values = append(r.values, value)
	r.indexes[value] = index
	return index
}

func actionReference[T any](d *actionDecoder, values []T) T {
	index := d.uint()
	if index >= uint64(len(values)) {
		d.err = io.ErrUnexpectedEOF
		var zero T
		return zero
	}
	return values[index]
}

type moduleActionSpan struct {
	offset int64
	length int64
	count  int
}

const moduleActionBufferLimit = 4 * 1024 * 1024

// EnableModuleActionSpill stores module build definitions in an anonymous
// temporary file during full analysis. Call it before PrepareBuildActions and
// close it after the Ninja file and any weighted outputs have been written.
func (c *Context) EnableModuleActionSpill(dir string) error {
	if c.GetIncrementalEnabled() || c.captureBuildParams || c.buildActionsReady || c.moduleActions != nil {
		return fmt.Errorf("module action spill requires a new full analysis")
	}
	store, err := newModuleActionStore(dir)
	if err != nil {
		return err
	}
	c.moduleActions = store
	return nil
}

func (c *Context) CloseModuleActionSpill() error {
	return c.moduleActions.file.Close()
}

func newModuleActionStore(dir string) (*moduleActionStore, error) {
	f, err := os.CreateTemp(dir, ".module-actions-*")
	if err != nil {
		return nil, err
	}
	// The spool is private to this process. Unlink the path so a failed or
	// interrupted build cannot leave a multi-gigabyte temporary file behind.
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	return &moduleActionStore{file: f, out: bufio.NewWriterSize(f, 1024*1024)}, nil
}

func (s *moduleActionStore) append(defs []*buildDef) (moduleActionSpan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	offset := s.end
	encoder := actionEncoder{store: s, data: s.buf}
	for _, def := range defs {
		encoder.data = encoder.data[:0]
		encoder.buildDef(def)
		var header [binary.MaxVarintLen64]byte
		size := binary.PutUvarint(header[:], uint64(len(encoder.data)))
		if _, err := s.out.Write(header[:size]); err != nil {
			return moduleActionSpan{}, err
		}
		if _, err := s.out.Write(encoder.data); err != nil {
			return moduleActionSpan{}, err
		}
		s.end += int64(size + len(encoder.data))
	}
	if cap(encoder.data) <= moduleActionBufferLimit {
		s.buf = encoder.data[:0]
	} else {
		s.buf = nil
	}
	return moduleActionSpan{offset: offset, length: s.end - offset, count: len(defs)}, nil
}

func (s *moduleActionStore) finish() error {
	err := s.out.Flush()
	s.out = nil
	s.buf = nil
	s.rules.indexes = nil
	s.vars.indexes = nil
	s.order.indexes = nil
	return err
}

type actionEncoder struct {
	store *moduleActionStore
	data  []byte
}

func (e *actionEncoder) uint(value uint64) {
	e.data = binary.AppendUvarint(e.data, value)
}

func (e *actionEncoder) text(value string) {
	e.uint(uint64(len(value)))
	e.data = append(e.data, value...)
}

func (e *actionEncoder) ninjaString(value *ninjaString) {
	if value == nil {
		e.uint(0)
		return
	}
	var refs []variableReference
	if value.variables != nil {
		refs = *value.variables
	}
	e.uint(uint64(len(refs)) + 1)
	e.text(value.str)
	for _, ref := range refs {
		e.uint(uint64(ref.start))
		e.uint(uint64(ref.end))
		e.uint(e.store.vars.index(ref.variable))
	}
}

func (e *actionEncoder) paths(parsed []*ninjaString, simple []string) {
	e.uint(uint64(len(parsed)))
	for _, path := range parsed {
		e.ninjaString(path)
	}
	e.uint(uint64(len(simple)))
	for _, path := range simple {
		e.text(path)
	}
}

func (e *actionEncoder) buildDef(def *buildDef) {
	e.uint(e.store.rules.index(storedRule{def.Rule, def.RuleDef}))
	e.text(def.Comment)
	e.paths(def.Outputs, def.OutputStrings)
	e.paths(def.ImplicitOutputs, def.ImplicitOutputStrings)
	e.paths(def.Inputs, def.InputStrings)
	e.paths(def.Implicits, def.ImplicitStrings)
	e.paths(def.OrderOnly, nil)
	e.uint(e.store.order.index(def.OrderOnlyStrings))
	e.paths(def.Validations, def.ValidationStrings)
	e.uint(uint64(len(def.Args)))
	for _, arg := range def.Args {
		e.uint(e.store.vars.index(arg.variable))
		e.ninjaString(arg.value)
	}
	e.ninjaString(def.depfile)
	e.ninjaString(def.description)
	e.text(def.deps)
	e.text(def.tags)
	var flags uint64
	if def.Default {
		flags |= 1
	}
	if def.phonyOutput {
		flags |= 2
	}
	e.uint(flags)
}

type actionDecoder struct {
	store *moduleActionStore
	data  []byte
	texts string
	pos   int
	err   error
}

func (d *actionDecoder) uint() uint64 {
	if d.err != nil {
		return 0
	}
	value, size := binary.Uvarint(d.data[d.pos:])
	if size <= 0 {
		d.err = io.ErrUnexpectedEOF
		return 0
	}
	d.pos += size
	return value
}

func (d *actionDecoder) count() int {
	value := d.uint()
	if value > uint64(len(d.data)-d.pos) {
		d.err = io.ErrUnexpectedEOF
		return 0
	}
	return int(value)
}

func (d *actionDecoder) text() string {
	size := d.count()
	value := d.texts[d.pos : d.pos+size]
	d.pos += size
	return value
}

func (d *actionDecoder) ninjaString() *ninjaString {
	count := d.uint()
	if count == 0 {
		return nil
	}
	value := &ninjaString{str: d.text()}
	if count-1 > uint64(len(d.data)-d.pos)/3 {
		d.err = io.ErrUnexpectedEOF
		return nil
	}
	if count > 1 {
		refs := make([]variableReference, int(count-1))
		for i := range refs {
			refs[i] = variableReference{
				start:    int32(d.uint()),
				end:      int32(d.uint()),
				variable: actionReference(d, d.store.vars.values),
			}
		}
		value.variables = &refs
	}
	return value
}

func (d *actionDecoder) paths() ([]*ninjaString, []string) {
	var parsed []*ninjaString
	if count := d.count(); count > 0 {
		parsed = make([]*ninjaString, count)
		for i := range parsed {
			parsed[i] = d.ninjaString()
		}
	}
	var simple []string
	if count := d.count(); count > 0 {
		simple = make([]string, count)
		for i := range simple {
			simple[i] = d.text()
		}
	}
	return parsed, simple
}

func (d *actionDecoder) buildDef() (buildDef, error) {
	rule := actionReference(d, d.store.rules.values)
	b := buildDef{Rule: rule.rule, RuleDef: rule.def, Comment: d.text()}
	b.Outputs, b.OutputStrings = d.paths()
	b.ImplicitOutputs, b.ImplicitOutputStrings = d.paths()
	b.Inputs, b.InputStrings = d.paths()
	b.Implicits, b.ImplicitStrings = d.paths()
	b.OrderOnly, _ = d.paths()
	b.OrderOnlyStrings = actionReference(d, d.store.order.values)
	b.Validations, b.ValidationStrings = d.paths()
	if count := d.count(); count > 0 {
		b.Args = make([]buildArg, count)
		for i := range b.Args {
			b.Args[i] = buildArg{actionReference(d, d.store.vars.values), d.ninjaString()}
		}
	}
	b.depfile = d.ninjaString()
	b.description = d.ninjaString()
	b.deps = d.text()
	b.tags = d.text()
	flags := d.uint()
	b.Default = flags&1 != 0
	b.phonyOutput = flags&2 != 0
	if d.err == nil && d.pos != len(d.data) {
		d.err = fmt.Errorf("unexpected data after temporary build definition")
	}
	return b, d.err
}

type moduleActionReader struct {
	store *moduleActionStore
	in    *bufio.Reader
	buf   []byte
}

func (s *moduleActionStore) newReader() *moduleActionReader {
	return &moduleActionReader{store: s, in: bufio.NewReaderSize(s.file, 128*1024)}
}

func (r *moduleActionReader) visit(span moduleActionSpan, visit func(*buildDef) error) error {
	r.in.Reset(io.NewSectionReader(r.store.file, span.offset, span.length))
	for i := 0; i < span.count; i++ {
		size, err := binary.ReadUvarint(r.in)
		if err != nil {
			return err
		}
		if size > uint64(span.length) || size > uint64(^uint(0)>>1) {
			return fmt.Errorf("invalid temporary build definition size %d", size)
		}
		if uint64(cap(r.buf)) < size {
			r.buf = make([]byte, size)
		}
		data := r.buf[:size]
		if _, err := io.ReadFull(r.in, data); err != nil {
			return err
		}
		d := actionDecoder{store: r.store, data: data, texts: string(data)}
		def, err := d.buildDef()
		if err != nil {
			return err
		}
		if err := visit(&def); err != nil {
			return err
		}
		if cap(r.buf) > moduleActionBufferLimit {
			r.buf = nil
		}
	}
	return nil
}
