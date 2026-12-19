package main

import (
	"strings"
	"testing"
)

// fakeNotifySenders swaps the sender seams and records which channels
// fired; restored on cleanup.
func fakeNotifySenders(t *testing.T) *[]string {
	t.Helper()
	var fired []string
	oldDing, oldMail := notifySendDing, notifySendMail
	notifySendDing = func(cfg *NotifyConfig, text string) error {
		fired = append(fired, "ding:"+text)
		return nil
	}
	notifySendMail = func(cfg *NotifyConfig, subject, text string) error {
		fired = append(fired, "mail:"+subject+"|"+text)
		return nil
	}
	t.Cleanup(func() { notifySendDing, notifySendMail = oldDing, oldMail })
	return &fired
}

func TestNotifyMatrixCrossSwitch(t *testing.T) {
	fired := fakeNotifySenders(t)
	cfg := &NotifyConfig{DingEnabled: true, MailEnabled: true}

	// Default matrix: every event to both channels (pre-matrix behaviour).
	m := defaultNotifyMatrix()
	for _, ev := range []string{notifyEventSubmission, notifyEventCheck, notifyEventFeedback} {
		*fired = nil
		if errs := dispatchEventNotifyWith(cfg, m, ev, "正文"); len(errs) != 0 {
			t.Fatalf("%s errs %v", ev, errs)
		}
		if len(*fired) != 2 {
			t.Fatalf("%s default fired %v want ding+mail", ev, *fired)
		}
	}

	// Cross switch: feedback ding off / mail on -> mail only;
	// check ding on / mail off -> ding only; submission unaffected.
	m.FeedbackDing = false
	m.CheckMail = false
	*fired = nil
	dispatchEventNotifyWith(cfg, m, notifyEventFeedback, "反馈")
	if len(*fired) != 1 || !strings.HasPrefix((*fired)[0], "mail:") {
		t.Fatalf("feedback cross: fired %v want mail only", *fired)
	}
	*fired = nil
	dispatchEventNotifyWith(cfg, m, notifyEventCheck, "检测")
	if len(*fired) != 1 || !strings.HasPrefix((*fired)[0], "ding:") {
		t.Fatalf("check cross: fired %v want ding only", *fired)
	}
	*fired = nil
	dispatchEventNotifyWith(cfg, m, notifyEventSubmission, "投稿")
	if len(*fired) != 2 {
		t.Fatalf("submission unaffected: fired %v want both", *fired)
	}

	// Channel master switch still gates: matrix on + channel off = no send.
	cfg.MailEnabled = false
	*fired = nil
	dispatchEventNotifyWith(cfg, defaultNotifyMatrix(), notifyEventFeedback, "反馈")
	if len(*fired) != 1 || !strings.HasPrefix((*fired)[0], "ding:") {
		t.Fatalf("master gate: fired %v want ding only", *fired)
	}
}

func TestNotifyMatrixPersistAndDefaults(t *testing.T) {
	a := newTestApp(t)
	m, tpl := a.loadNotifyMatrix()
	if m != defaultNotifyMatrix() || tpl.Check != "" || tpl.Feedback != "" {
		t.Fatalf("fresh defaults: %+v %+v", m, tpl)
	}
	m.FeedbackDing = false
	tpl.Feedback = "FB {type} {content}"
	if err := a.saveNotifyMatrix(m, tpl); err != nil {
		t.Fatal(err)
	}
	m2, tpl2 := a.loadNotifyMatrix()
	if m2.FeedbackDing || !m2.FeedbackMail || tpl2.Feedback != tpl.Feedback {
		t.Fatalf("round trip: %+v %+v", m2, tpl2)
	}
}

func TestRenderEventTemplate(t *testing.T) {
	got := renderEventTemplate("\u3010{type}\u3011{content} 联系 {contact} {unknown}",
		map[string]string{"type": "链接失效", "content": "打不开", "contact": "a@b.c"})
	want := "\u3010链接失效\u3011打不开 联系 a@b.c {unknown}"
	if got != want {
		t.Fatalf("render = %q want %q", got, want)
	}
}

func TestEventTemplateTextFallbackAndCustom(t *testing.T) {
	a := newTestApp(t)
	vars := map[string]string{"type": "其他", "content": "内容", "contact": "", "ip": "1.2.3.4", "time": "2026-12-19 12:00:00"}
	if got := a.eventTemplateText(notifyEventFeedback, vars, "默认文案"); got != "默认文案" {
		t.Fatalf("empty template should fall back, got %q", got)
	}
	m, tpl := a.loadNotifyMatrix()
	tpl.Feedback = "反馈:{type}/{content}"
	if err := a.saveNotifyMatrix(m, tpl); err != nil {
		t.Fatal(err)
	}
	if got := a.eventTemplateText(notifyEventFeedback, vars, "默认文案"); got != "反馈:其他/内容" {
		t.Fatalf("custom template = %q", got)
	}
	// Check template unset still falls back independently.
	if got := a.eventTemplateText(notifyEventCheck, vars, "检测默认"); got != "检测默认" {
		t.Fatalf("check fallback = %q", got)
	}
}
