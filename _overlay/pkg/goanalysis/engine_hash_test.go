package goanalysis

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// privateFact transmits a private field of a nested type by its own encoding.
type privateFact struct {
	nested nestedState
	list   []nestedState
}

type nestedState struct{ closes bool }

func (f *privateFact) GobEncode() ([]byte, error) {
	data := []byte{0}
	if f.nested.closes {
		data[0] = 1
	}
	for _, s := range f.list {
		if s.closes {
			data = append(data, 1)
		} else {
			data = append(data, 0)
		}
	}
	return data, nil
}

func (f *privateFact) GobDecode(data []byte) error {
	f.nested.closes = data[0] == 1
	for _, b := range data[1:] {
		f.list = append(f.list, nestedState{closes: b == 1})
	}
	return nil
}

func TestHashFactCoversNestedPrivateFields(t *testing.T) {
	hash := func(f *privateFact) string {
		data, err := f.GobEncode()
		require.NoError(t, err)
		var decoded privateFact
		require.NoError(t, decoded.GobDecode(data))
		var b bytes.Buffer
		require.NoError(t, hashFact(&b, &decoded))
		return b.String()
	}
	open, closed := nestedState{}, nestedState{closes: true}
	assert.NotEqual(t, hash(&privateFact{nested: open}), hash(&privateFact{nested: closed}))
	assert.NotEqual(t, hash(&privateFact{list: []nestedState{open}}), hash(&privateFact{list: []nestedState{closed}}))
	assert.Equal(t, hash(&privateFact{nested: closed}), hash(&privateFact{nested: closed}))
}
