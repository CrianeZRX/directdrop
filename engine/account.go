package main

// 这台 Mac 登录的 iCloud 账户，只用来显示在自己的窗口里，方便核对两台 Mac 是不是同一个账户。
// 不写进名片、日志和诊断信息。

import (
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"time"
)

func (n *Node) accountLoop() {
	for {
		a := platformAccount()
		n.mu.Lock()
		changed := a != n.account
		n.account = a
		n.mu.Unlock()
		if changed {
			n.hub.changed()
		}
		if !sleep(n.ctx, time.Minute) {
			return
		}
	}
}

// parseAccounts 从 MobileMeAccounts 偏好设置（XML plist）里找出开着 iCloud 云盘的那个账户。
// 只在“互联网账户”里添加的其他 iCloud 账户没有云盘，不能认错。
func parseAccounts(plist string) string {
	v, err := parsePlist(plist)
	if err != nil {
		return ""
	}
	root, _ := v.(map[string]any)
	list, _ := root["Accounts"].([]any)
	first := ""
	for _, x := range list {
		acc, _ := x.(map[string]any)
		id, _ := acc["AccountID"].(string)
		if id == "" {
			continue
		}
		if first == "" {
			first = id
		}
		services, _ := acc["Services"].([]any)
		for _, y := range services {
			s, _ := y.(map[string]any)
			if on, _ := s["Enabled"].(bool); on && s["Name"] == "MOBILE_DOCUMENTS" {
				return id
			}
		}
	}
	return first
}

// parsePlist 解析 XML 格式的 plist：字典、数组、布尔值，其余一律当作字符串。
func parsePlist(s string) (any, error) {
	d := xml.NewDecoder(strings.NewReader(s))
	next := func() (xml.Token, error) { // 跳过空白、注释和声明
		for {
			t, err := d.Token()
			if err != nil {
				return nil, err
			}
			switch t.(type) {
			case xml.StartElement, xml.EndElement:
				return t, nil
			}
		}
	}
	var value func(xml.StartElement, int) (any, error)
	value = func(e xml.StartElement, depth int) (any, error) {
		if depth > 32 {
			return nil, errors.New("plist 嵌套太深")
		}
		switch e.Name.Local {
		case "true", "false":
			return e.Name.Local == "true", d.Skip()
		case "dict", "array":
			m, a := map[string]any{}, []any{}
			key := ""
			for {
				t, err := next()
				if err != nil {
					return nil, err
				}
				c, ok := t.(xml.StartElement)
				if !ok {
					if e.Name.Local == "dict" {
						return m, nil
					}
					return a, nil
				}
				if c.Name.Local == "key" {
					if err := d.DecodeElement(&key, &c); err != nil {
						return nil, err
					}
					continue
				}
				v, err := value(c, depth+1)
				if err != nil {
					return nil, err
				}
				m[key], a = v, append(a, v)
			}
		}
		var s string
		err := d.DecodeElement(&s, &e)
		return s, err
	}
	for {
		t, err := next()
		if err != nil {
			if err == io.EOF {
				err = errors.New("空的 plist")
			}
			return nil, err
		}
		if e, ok := t.(xml.StartElement); ok && e.Name.Local != "plist" {
			return value(e, 0)
		}
	}
}
