package main

import (
	"sync"
	"testing"
	"time"
)

func TestTTLCacheExpiry(t *testing.T) {
	c := newTTLCache[string](8, func(string) time.Duration { return 30 * time.Millisecond })
	c.Put("a", "1")
	if v, ok := c.Get("a"); !ok || v != "1" {
		t.Fatalf("Get = %q, %v", v, ok)
	}
	time.Sleep(60 * time.Millisecond)
	if _, ok := c.Get("a"); ok {
		t.Fatal("过期条目不应命中")
	}
	if _, ok := c.Get("missing"); ok {
		t.Fatal("不存在的键不应命中")
	}
}

// 命中与未命中用不同 TTL 时，未命中要先过期：否则一个暂时取不到的仓库会被藏满整个命中周期。
func TestTTLCachePerValueTTL(t *testing.T) {
	c := newTTLCache[*string](8, func(v *string) time.Duration {
		if v == nil {
			return 20 * time.Millisecond
		}
		return time.Hour
	})
	hit := "ok"
	c.Put("hit", &hit)
	c.Put("miss", nil)
	time.Sleep(50 * time.Millisecond)
	if v, ok := c.Get("hit"); !ok || v == nil || *v != "ok" {
		t.Fatalf("命中条目应保留：%v %v", v, ok)
	}
	if _, ok := c.Get("miss"); ok {
		t.Fatal("nil 值应按更短的 TTL 过期")
	}
}

// 满了先清过期、再清全部：只清全部会让热键在同一秒里被反复丢弃。
func TestTTLCacheEvictionPrefersExpired(t *testing.T) {
	c := newTTLCache[string](2, func(v string) time.Duration {
		if v == "long" {
			return time.Hour
		}
		return time.Millisecond
	})
	c.Put("keep", "long")
	c.Put("stale", "short")
	time.Sleep(30 * time.Millisecond)
	c.Put("new", "long")
	if _, ok := c.Get("keep"); !ok {
		t.Fatal("未过期的条目不应被淘汰")
	}
	if _, ok := c.Get("stale"); ok {
		t.Fatal("过期条目应被清掉")
	}
	if _, ok := c.Get("new"); !ok {
		t.Fatal("新条目应写入")
	}
}

func TestTTLCacheReset(t *testing.T) {
	c := newTTLCache[string](8, func(string) time.Duration { return time.Hour })
	c.Put("a", "1")
	c.Reset()
	if _, ok := c.Get("a"); ok {
		t.Fatal("Reset 后不应命中")
	}
}

// 三个缓存都被后台任务并发读写，这里只验证并发下不 panic、不丢锁。
func TestTTLCacheConcurrent(t *testing.T) {
	c := newTTLCache[int](64, func(int) time.Duration { return time.Minute })
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				c.Put("k", i*j)
				c.Get("k")
				if j%50 == 0 {
					c.Reset()
				}
			}
		}(i)
	}
	wg.Wait()
}
