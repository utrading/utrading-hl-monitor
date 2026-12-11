package processor

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/utrading/utrading-hl-monitor/internal/cache"
	"github.com/utrading/utrading-hl-monitor/internal/dao"
	"github.com/utrading/utrading-hl-monitor/internal/models"
	"github.com/utrading/utrading-hl-monitor/internal/monitor"
	"github.com/utrading/utrading-hl-monitor/internal/nats"
)

// newSignalTestProcessor 建一个能走完 flushOrder（含信号落库）的处理器；batchWriter 可为 nil
func newSignalTestProcessor(t *testing.T, publisher Publisher, batchWriter *BatchWriter) *OrderProcessor {
	db := setupTestDB(t)
	require.NoError(t, db.AutoMigrate(&models.HlAddressSignal{}))
	dao.InitDAO(db)

	positionBalanceCache := cache.NewPositionBalanceCache()
	positionBalanceCache.Set("0x789", 10000.0, 50000.0, &models.SpotBalancesData{}, &models.FuturesPositionsData{})
	p := NewOrderProcessor(publisher, batchWriter, cache.NewDedupCache(30*time.Minute),
		cache.NewSymbolCache(), positionBalanceCache, cache.NewPairCategoryCache())
	t.Cleanup(p.Stop)
	return p
}

// gatingStatusTracker 上膛之后把「查状态」这一步卡住：位置在查完去重之后、进聚合之前
type gatingStatusTracker struct {
	OrderStatusTracker
	armed   atomic.Bool
	fired   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (g *gatingStatusTracker) GetStatus(address string, oid int64) (string, bool) {
	status, found := g.OrderStatusTracker.GetStatus(address, oid)
	if g.armed.Load() && g.fired.CompareAndSwap(false, true) {
		close(g.entered)
		<-g.release
	}
	return status, found
}

// spyingDeduper 上膛之后，记录目标订单每次查去重时待处理表里有几条订单
type spyingDeduper struct {
	cache.DedupCacheInterface
	target  func(address string, oid int64, direction string) bool
	pending func() int
	armed   atomic.Bool

	mu     sync.Mutex
	counts []int
}

func (s *spyingDeduper) IsSeen(address string, oid int64, direction string) bool {
	seen := s.DedupCacheInterface.IsSeen(address, oid, direction)
	if s.armed.Load() && s.target(address, oid, direction) {
		s.mu.Lock()
		s.counts = append(s.counts, s.pending())
		s.mu.Unlock()
	}
	return seen
}

func (s *spyingDeduper) pendingCounts() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.counts)
}

// TestOrderProcessor_LateFillDoesNotResendSignal 迟到成交跨过 flush 时，同一订单不能再发一条信号。
// 成交查完去重、还没进聚合，订单恰好被 flush 发了信号；它再进聚合会建出一条新订单，
// 之后被再次 flush，跟随端就收到同一笔订单的第二条信号。
func TestOrderProcessor_LateFillDoesNotResendSignal(t *testing.T) {
	publisher := newMockPublisher()
	bw := NewBatchWriter(nil) // 不启动，只看有没有东西排队落库
	p := newSignalTestProcessor(t, publisher, bw)

	const oid = int64(7001)
	const dir = "Open Long"
	target := func(address string, o int64, direction string) bool {
		return address == "0x789" && o == oid && direction == dir
	}
	spy := &spyingDeduper{DedupCacheInterface: p.deduper, target: target, pending: p.ActiveCount}
	p.deduper = spy
	gate := &gatingStatusTracker{
		OrderStatusTracker: p.statusTracker,
		entered:            make(chan struct{}),
		release:            make(chan struct{}),
	}
	p.statusTracker = gate

	key := p.orderKey("0x789", oid, dir)
	require.NoError(t, p.HandleMessage(fillMsg("0x789", oid, 1, dir, dir)))
	require.Equal(t, 1, p.ActiveCount())

	// 迟到成交用反手订单拆出来的：成交里的方向与聚合方向不同，去重只认聚合方向
	gate.armed.Store(true)
	lateDone := make(chan error, 1)
	go func() { lateDone <- p.HandleMessage(fillMsg("0x789", oid, 2, dir, "Long > Short")) }()
	<-gate.entered

	p.flushOrder(key, "status", "filled")
	require.Equal(t, 1, publisher.GetSignalCount())
	queued := len(bw.queue)
	spy.armed.Store(true)

	close(gate.release)
	select {
	case err := <-lateDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("迟到成交没有处理完")
	}

	// 复查要在建单之后：查的时候它建出的订单已经在表里，撤掉的才是这条多余的
	assert.Equal(t, []int{1}, spy.pendingCounts(), "迟到成交复查去重的时机不对")
	assert.Equal(t, 0, p.ActiveCount(), "迟到成交建出的订单还留在待处理表里")
	assert.Equal(t, 0.0, orderAggregationGauge(), "多余的订单撤掉后指标没跟着更新")
	// 落库会用「没发过」盖掉同一订单的记录，重启回填就漏了它
	assert.Equal(t, queued, len(bw.queue), "多余的订单不该落库")

	p.flushOrder(key, "timeout", "filled")

	assert.Equal(t, 1, publisher.GetSignalCount(), "同一笔订单发了第二条信号")
}

// TestOrderProcessor_FlushSkipsOrderAlreadySent 信号发出之后才建出来的订单，flush 时不再发。
// 两笔迟到成交并发处理（队列满时降级同步处理）才会留下这种订单：一笔刚建出来还没复查去重，
// 另一笔已经让它触发 flush。
func TestOrderProcessor_FlushSkipsOrderAlreadySent(t *testing.T) {
	publisher := newMockPublisher()
	p := newSignalTestProcessor(t, publisher, nil)

	const oid = int64(7002)
	const dir = "Open Long"
	key := p.orderKey("0x789", oid, dir)
	require.NoError(t, p.HandleMessage(fillMsg("0x789", oid, 1, dir, dir)))
	p.flushOrder(key, "status", "filled")
	require.Equal(t, 1, publisher.GetSignalCount())

	p.pendingOrders.Set(key, &PendingOrder{
		Aggregation:          aggFor("0x789", oid, dir),
		FirstFillTime:        time.Now(),
		SymbolCache:          p.symbolCache,
		PositionBalanceCache: p.positionBalanceCache,
	})
	monitor.SetOrderAggregationActive(1)

	p.flushOrder(key, "status", "filled")

	assert.Equal(t, 1, publisher.GetSignalCount(), "信号发出后才建出来的订单又被发了一条")
	assert.Equal(t, 0, p.ActiveCount(), "多余的订单还留在待处理表里")
	assert.Equal(t, 0.0, orderAggregationGauge(), "多余的订单移除后指标没跟着更新")
}

// blockingPublisher 第一条信号卡在发布里，让同一订单的另一次 flush 跑起来
type blockingPublisher struct {
	published atomic.Int32
	entered   chan struct{}
	release   chan struct{}
}

func (b *blockingPublisher) PublishAddressSignal(*nats.HlAddressSignal) error {
	if b.published.Add(1) == 1 {
		close(b.entered)
		<-b.release
	}
	return nil
}

// TestOrderProcessor_ConcurrentFlushesPublishOnce 同一订单的两次 flush 并发执行，只发一条信号。
// 终态更新连着到两次、或终态更新撞上超时扫描，协程池里就有两个 flush 同时跑；
// 从「查 SignalSent」到「写 SignalSent」之间没同步，会各发一条。
func TestOrderProcessor_ConcurrentFlushesPublishOnce(t *testing.T) {
	publisher := &blockingPublisher{entered: make(chan struct{}), release: make(chan struct{})}
	p := newSignalTestProcessor(t, publisher, nil)
	p.deduper = nil // 不靠去重缓存，只靠订单自己的锁

	const oid = int64(7003)
	const dir = "Open Long"
	key := p.orderKey("0x789", oid, dir)
	require.NoError(t, p.HandleMessage(fillMsg("0x789", oid, 1, dir, dir)))

	done := make(chan struct{}, 2)
	flush := func() { p.flushOrder(key, "status", "filled"); done <- struct{}{} }
	go flush()
	<-publisher.entered
	go flush()
	// 第二次 flush 要么已经卡在订单锁上，要么还没开始；两种情况放行后都只该有一条信号
	time.Sleep(50 * time.Millisecond)
	close(publisher.release)
	for range 2 {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("flush 没有结束")
		}
	}

	assert.Equal(t, int32(1), publisher.published.Load(), "同一笔订单发了第二条信号")
	assert.Equal(t, 0, p.ActiveCount())
	assert.Equal(t, 0.0, orderAggregationGauge())
}
