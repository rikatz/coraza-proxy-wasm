package wasmplugin

import (
	"sync/atomic"
	"testing"

	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/debuglog"
	"github.com/stretchr/testify/require"
)

func testManagedWAF(t *testing.T, closed *atomic.Int32) *managedWAF {
	t.Helper()
	waf, err := coraza.NewWAF(coraza.NewWAFConfig())
	require.NoError(t, err)
	return &managedWAF{
		waf: waf,
		close: func() error {
			closed.Add(1)
			return nil
		},
	}
}

func TestWAFMapDefersCloseUntilLastTransaction(t *testing.T) {
	var oldClosed atomic.Int32
	var newClosed atomic.Int32
	old := testManagedWAF(t, &oldClosed)
	newWAF := testManagedWAF(t, &newClosed)

	m := newWAFMap(0)
	m.setDefaultWAF(old)
	acquired, _, err := m.acquire("example.test")
	require.NoError(t, err)
	require.Same(t, old, acquired)

	m.setDefaultWAF(newWAF)
	require.Equal(t, int32(0), oldClosed.Load())

	m.release(acquired)
	require.Equal(t, int32(1), oldClosed.Load())

	m.retireAll()
	require.Equal(t, int32(1), oldClosed.Load())
	require.Equal(t, int32(1), newClosed.Load())
}

func TestWAFMapClosesReplacedIdleWAF(t *testing.T) {
	var oldClosed atomic.Int32
	var newClosed atomic.Int32
	old := testManagedWAF(t, &oldClosed)
	newWAF := testManagedWAF(t, &newClosed)

	m := newWAFMap(0)
	m.setDefaultWAF(old)
	m.setDefaultWAF(newWAF)

	require.Equal(t, int32(1), oldClosed.Load())
	m.retireAll()
	require.Equal(t, int32(1), newClosed.Load())
}

func TestWAFMapKeepsAuthorityHandleWhenDefaultChanges(t *testing.T) {
	var oldClosed atomic.Int32
	var newClosed atomic.Int32
	old := testManagedWAF(t, &oldClosed)
	newWAF := testManagedWAF(t, &newClosed)

	m := newWAFMap(1)
	require.NoError(t, m.put("example.test", old))
	m.setDefaultWAF(old)
	m.setDefaultWAF(newWAF)

	require.Equal(t, int32(0), oldClosed.Load())
	m.retireAll()
	require.Equal(t, int32(1), oldClosed.Load())
	require.Equal(t, int32(1), newClosed.Load())
}

func TestWAFMapRetireAllDeduplicatesHandles(t *testing.T) {
	var closed atomic.Int32
	waf := testManagedWAF(t, &closed)
	m := newWAFMap(1)
	require.NoError(t, m.put("example.test", waf))
	m.setDefaultWAF(waf)

	m.retireAll()

	require.Equal(t, int32(1), closed.Load())
}

func TestHttpStreamDoneReleasesWAFOnce(t *testing.T) {
	var closed atomic.Int32
	waf := testManagedWAF(t, &closed)
	m := newWAFMap(0)
	m.setDefaultWAF(waf)

	acquired, _, err := m.acquire("example.test")
	require.NoError(t, err)
	tx := acquired.waf.NewTransaction()
	ctx := &httpContext{
		perAuthorityWAFs: &m,
		waf:              acquired,
		tx:               tx,
		logger:           debuglog.Default(),
	}
	m.retire(waf)

	ctx.OnHttpStreamDone()
	ctx.OnHttpStreamDone()

	require.Nil(t, ctx.tx)
	require.Nil(t, ctx.waf)
	require.Equal(t, int32(1), closed.Load())
}
