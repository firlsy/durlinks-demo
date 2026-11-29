package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 通知推送：钉钉自定义机器人 + SMTP 邮件。
// 投稿成功后在后台 goroutine 里发送，发送失败只写日志，不影响用户提交结果。

// notifyPayload 渲染通知模板用的数据。
type notifyPayload struct {
	Code    string
	IP      string
	Count   int
	Library string
	Items   []string
	At      time.Time
}

// renderNotify 把模板里的 {code} {ip} {count} {library} {items} {time} 换成实际内容。
func renderNotify(tpl string, p notifyPayload) string {
	if strings.TrimSpace(tpl) == "" {
		tpl = defaultNotifyTemplate
	}
	if p.At.IsZero() {
		p.At = time.Now()
	}
	items := "(无)"
	if len(p.Items) > 0 {
		items = strings.Join(p.Items, "\n")
	}
	repl := strings.NewReplacer(
		"{code}", p.Code,
		"{ip}", p.IP,
		"{count}", strconv.Itoa(p.Count),
		"{library}", p.Library,
		"{items}", items,
		"{time}", p.At.Local().Format("2006-01-02 15:04:05"),
	)
	return repl.Replace(tpl)
}

// notifyTitle 取模板第一行作为邮件主题 / 日志摘要。
func notifyTitle(text string, fallback string) string {
	line := strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
	if line == "" {
		return fallback
	}
	if len([]rune(line)) > 80 {
		line = string([]rune(line)[:80]) + "…"
	}
	return line
}

// sendDing 通过钉钉自定义机器人 webhook 发文本消息，支持「加签」安全设置。
func sendDing(cfg *NotifyConfig, text string) error {
	hook := strings.TrimSpace(cfg.DingWebhook)
	if hook == "" {
		return fmt.Errorf("钉钉 webhook 未填写")
	}
	if secret := strings.TrimSpace(cfg.DingSecret); secret != "" {
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(ts + "\n" + secret))
		sign := url.QueryEscape(base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		sep := "?"
		if strings.Contains(hook, "?") {
			sep = "&"
		}
		hook = hook + sep + "timestamp=" + ts + "&sign=" + sign
	}
	// webhook 是管理员填写的外部地址，必须走公网白名单；否则测试接口会变成
	// 可读响应的 SSRF，能探测内网服务与云元数据。
	if _, err := validatePublicHTTPURL(hook); err != nil {
		return fmt.Errorf("webhook 地址被拒绝：%v", err)
	}
	body, _ := json.Marshal(map[string]any{
		"msgtype": "text",
		"text":    map[string]string{"content": text},
	})
	resp, err := publicHTTPClient().Post(hook, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("钉钉返回 %d：%s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if json.Unmarshal(raw, &out) == nil && out.ErrCode != 0 {
		return fmt.Errorf("钉钉错误 %d：%s", out.ErrCode, out.ErrMsg)
	}
	return nil
}

// sendMail 通过 SMTP 发送纯文本邮件。UseTLS=true 走 465 直连 TLS，否则用 STARTTLS 自动协商。
func sendMail(cfg *NotifyConfig, subject, text string) error {
	host := strings.TrimSpace(cfg.SmtpHost)
	port := cfg.SmtpPort
	if port <= 0 {
		port = 465
		if !cfg.UseTLS {
			port = 587
		}
	}
	from := strings.TrimSpace(cfg.MailFrom)
	if from == "" {
		from = strings.TrimSpace(cfg.SmtpUser)
	}
	if host == "" || from == "" {
		return fmt.Errorf("SMTP 主机或发件人未填写")
	}
	to := splitMailList(cfg.MailTo)
	if len(to) == 0 {
		return fmt.Errorf("收件人未填写")
	}
	var auth smtp.Auth
	if strings.TrimSpace(cfg.SmtpUser) != "" {
		auth = smtp.PlainAuth("", cfg.SmtpUser, cfg.SmtpPassword, host)
	}
	msg := buildMail(from, to, subject, text)
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if cfg.UseTLS {
		conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err != nil {
			return err
		}
		c, err := smtp.NewClient(conn, host)
		if err != nil {
			conn.Close()
			return err
		}
		defer c.Close()
		if auth != nil {
			if err := c.Auth(auth); err != nil {
				return err
			}
		}
		if err := c.Mail(from); err != nil {
			return err
		}
		for _, rcpt := range to {
			if err := c.Rcpt(rcpt); err != nil {
				return err
			}
		}
		wc, err := c.Data()
		if err != nil {
			return err
		}
		if _, err := wc.Write(msg); err != nil {
			return err
		}
		if err := wc.Close(); err != nil {
			return err
		}
		return c.Quit()
	}
	return smtp.SendMail(addr, auth, from, to, msg)
}

func splitMailList(s string) []string {
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == ' ' })
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if strings.Contains(p, "@") {
			out = append(out, p)
		}
	}
	return out
}

// buildMail 组装一封 UTF-8 纯文本邮件（主题做 RFC2047 编码，避免中文变乱码）。
func buildMail(from string, to []string, subject, text string) []byte {
	var b strings.Builder
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + strings.Join(to, ", ") + "\r\n")
	b.WriteString("Subject: =?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(subject)) + "?=\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	b.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n\r\n")
	b.WriteString(strings.ReplaceAll(text, "\n", "\r\n"))
	return []byte(b.String())
}

// dispatchNotify 按配置把同一条通知发到已启用的渠道，错误汇总返回。
func (a *App) dispatchNotify(text string) []string {
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		return []string{"读取通知配置失败：" + err.Error()}
	}
	var errs []string
	if cfg.DingEnabled {
		if err := sendDing(cfg, text); err != nil {
			errs = append(errs, "钉钉："+err.Error())
		}
	}
	if cfg.MailEnabled {
		if err := sendMail(cfg, notifyTitle(text, "新投稿"), text); err != nil {
			errs = append(errs, "邮件："+err.Error())
		}
	}
	return errs
}

// notifySubmission 在投稿入库后异步推送，不阻塞用户请求。
func (a *App) notifySubmission(p notifyPayload) {
	go func() {
		cfg, err := a.loadNotifyConfig()
		if err != nil {
			a.logf("通知配置读取失败：%v", err)
			return
		}
		if !cfg.DingEnabled && !cfg.MailEnabled {
			return
		}
		text := renderNotify(cfg.Template, p)
		if cfg.DingEnabled {
			if err := sendDing(cfg, text); err != nil {
				a.logf("投稿通知（钉钉）发送失败：%v", err)
			}
		}
		if cfg.MailEnabled {
			if err := sendMail(cfg, notifyTitle(text, "新投稿"), text); err != nil {
				a.logf("投稿通知（邮件）发送失败：%v", err)
			}
		}
	}()
}
