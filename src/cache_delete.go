package main

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const (
	maxCacheDeleteBatch   = 100
	maxPendingCacheDelete = 1000
	cacheDeleteTimeout    = 10 * time.Second
)

var (
	cacheDeleteDelay = 5 * time.Second
	cacheDeletes     = &cacheDeleter{}
)

type cacheDeleteKey struct {
	client any
	token  string
	chat   string
}

type cacheDeleteQueue struct {
	bot     *tgbotapi.BotAPI
	ids     []int
	timer   *time.Timer
	sending bool
	done    chan struct{}
}

type cacheDeleter struct {
	mu     sync.Mutex
	queues map[cacheDeleteKey]*cacheDeleteQueue
}

func enqueueCacheDelete(bot *tgbotapi.BotAPI, chat string, messageIDs ...int) {
	cacheDeletes.enqueue(bot, chat, messageIDs...)
}

func flushCacheDeletes(bot *tgbotapi.BotAPI) {
	cacheDeletes.flush(bot)
}

func clearCacheDeletes() {
	cacheDeletes.clear()
}

func cacheDeleteClientKey(bot *tgbotapi.BotAPI) any {
	client := bot.Client
	if scoped, ok := client.(inlineTelegramClient); ok {
		client = scoped.client
	}
	return client
}

func (q *cacheDeleteQueue) add(messageIDs []int) bool {
	added := false
	for _, id := range messageIDs {
		if id <= 0 || slices.Contains(q.ids, id) {
			continue
		}
		q.ids = append(q.ids, id)
		added = true
	}
	if len(q.ids) > maxPendingCacheDelete {
		q.ids = q.ids[len(q.ids)-maxPendingCacheDelete:]
	}
	return added
}

func (d *cacheDeleter) enqueue(bot *tgbotapi.BotAPI, chat string, messageIDs ...int) {
	if bot == nil || chat == "" || len(messageIDs) == 0 {
		return
	}
	key := cacheDeleteKey{client: cacheDeleteClientKey(bot), token: bot.Token, chat: chat}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.queues == nil {
		d.queues = make(map[cacheDeleteKey]*cacheDeleteQueue)
	}
	q := d.queues[key]
	if q == nil {
		q = &cacheDeleteQueue{}
		d.queues[key] = q
	}
	q.bot = telegramWithContext(bot, context.Background())
	if !q.add(messageIDs) {
		if len(q.ids) == 0 && !q.sending && q.timer == nil {
			delete(d.queues, key)
		}
		return
	}
	if !q.sending && q.timer == nil {
		q.timer = time.AfterFunc(cacheDeleteDelay, func() { d.flushKey(key) })
	}
}

func (d *cacheDeleter) flushKey(key cacheDeleteKey) {
	d.mu.Lock()
	q := d.queues[key]
	if q == nil || q.sending {
		d.mu.Unlock()
		return
	}
	q.timer = nil
	if len(q.ids) == 0 {
		delete(d.queues, key)
		d.mu.Unlock()
		return
	}
	batch, sendBot := d.takeBatchLocked(q)
	d.mu.Unlock()

	deleteCacheBatch(sendBot, key.chat, batch)
	d.finishSend(key, q, true)
}

func (d *cacheDeleter) nextPendingLocked(clientKey any, token string) (cacheDeleteKey, *cacheDeleteQueue, chan struct{}) {
	for k, q := range d.queues {
		if k.client != clientKey || k.token != token {
			continue
		}
		if q.sending {
			if q.done == nil {
				q.done = make(chan struct{})
			}
			return k, nil, q.done
		}
		if len(q.ids) > 0 {
			return k, q, nil
		}
		delete(d.queues, k)
	}
	return cacheDeleteKey{}, nil, nil
}

func (d *cacheDeleter) flush(bot *tgbotapi.BotAPI) {
	if bot == nil {
		return
	}
	clientKey := cacheDeleteClientKey(bot)
	for {
		d.mu.Lock()
		key, target, wait := d.nextPendingLocked(clientKey, bot.Token)
		if wait != nil {
			d.mu.Unlock()
			<-wait
			continue
		}
		if target == nil {
			d.mu.Unlock()
			return
		}
		if target.timer != nil {
			target.timer.Stop()
			target.timer = nil
		}
		batch, sendBot := d.takeBatchLocked(target)
		d.mu.Unlock()

		deleteCacheBatch(sendBot, key.chat, batch)
		d.finishSend(key, target, false)
	}
}

func (d *cacheDeleter) clear() {
	for {
		d.mu.Lock()
		var wait chan struct{}
		for k, q := range d.queues {
			if q.timer != nil {
				q.timer.Stop()
				q.timer = nil
			}
			q.ids = nil
			if q.sending {
				if q.done == nil {
					q.done = make(chan struct{})
				}
				wait = q.done
				continue
			}
			delete(d.queues, k)
		}
		d.mu.Unlock()
		if wait == nil {
			return
		}
		<-wait
	}
}

func (d *cacheDeleter) takeBatchLocked(q *cacheDeleteQueue) ([]int, *tgbotapi.BotAPI) {
	n := min(len(q.ids), maxCacheDeleteBatch)
	batch := append([]int(nil), q.ids[:n]...)
	q.ids = q.ids[n:]
	q.sending = true
	return batch, q.bot
}

func (d *cacheDeleter) finishSend(key cacheDeleteKey, q *cacheDeleteQueue, reschedule bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	q.sending = false
	if q.done != nil {
		close(q.done)
		q.done = nil
	}
	if len(q.ids) == 0 {
		if q.timer == nil {
			delete(d.queues, key)
		}
		return
	}
	if reschedule && q.timer == nil {
		q.timer = time.AfterFunc(cacheDeleteDelay, func() { d.flushKey(key) })
	}
}

func deleteCacheBatch(bot *tgbotapi.BotAPI, chat string, ids []int) {
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cacheDeleteTimeout)
	defer cancel()
	scoped := telegramWithContext(bot, ctx)
	if len(ids) == 1 {
		chatID, channel, err := inlineCacheTarget(chat)
		if err != nil {
			return
		}
		deletion := tgbotapi.DeleteMessageConfig{ChatID: chatID, ChannelUsername: channel, MessageID: ids[0]}
		if _, err := scoped.Request(deletion); err != nil {
			log.Printf("deleting inline cache message: %v", err)
		}
		return
	}
	encoded, _ := json.Marshal(ids)
	params := tgbotapi.Params{"chat_id": chat, "message_ids": string(encoded)}
	if _, err := scoped.MakeRequest("deleteMessages", params); err != nil {
		log.Printf("deleting inline cache messages: %v", err)
	}
}
