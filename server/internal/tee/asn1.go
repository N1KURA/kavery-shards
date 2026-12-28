package tee

import (
	"errors"
	"fmt"
)

// Минимальный DER-парсер (TLV) для расширения Android Key Attestation.
// Достаточно: классы universal/context-specific, constructed, высокие
// номера тегов (AuthorizationList использует контекстные теги до [720]).

var errDER = errors.New("tee: невалидный DER")

// derTagClass классы ASN.1.
const (
	classUniversal = 0
	classContext   = 2
)

// derNode — узел DER-дерева.
type derNode struct {
	class       byte
	tag         uint64
	constructed bool
	value       []byte     // содержимое (для примитивов)
	children    []*derNode // для constructed
}

// parseDER — разобрать один TLV из buf; вернуть узел и число прочитанных байт.
func parseDER(buf []byte) (*derNode, int, error) {
	if len(buf) < 2 {
		return nil, 0, errDER
	}
	ident := buf[0]
	class := ident >> 6
	constructed := ident&0x20 != 0
	tagNum := uint64(ident & 0x1F)
	pos := 1
	if tagNum == 0x1F { // высокий номер тега: продолжение 7-битными группами
		tagNum = 0
		for i := 0; i < 4; i++ {
			if pos >= len(buf) {
				return nil, 0, errDER
			}
			b := buf[pos]
			pos++
			tagNum = tagNum<<7 | uint64(b&0x7F)
			if b&0x80 == 0 {
				break
			}
		}
	}
	if pos >= len(buf) {
		return nil, 0, errDER
	}
	length := int(buf[pos])
	pos++
	switch {
	case length < 0x80: // короткая форма
	case length == 0x80:
		return nil, 0, fmt.Errorf("%w: неопределённая длина", errDER)
	case length == 0xFF:
		return nil, 0, errDER
	default: // длинная форма: length младших бит — число байт длины
		n := length & 0x7F
		if n > 4 || pos+n > len(buf) {
			return nil, 0, errDER
		}
		length = 0
		for i := 0; i < n; i++ {
			length = length<<8 | int(buf[pos+i])
		}
		pos += n
	}
	if pos+length > len(buf) {
		return nil, 0, errDER
	}
	content := buf[pos : pos+length]
	node := &derNode{class: class, tag: tagNum, constructed: constructed, value: content}
	if constructed {
		rest := content
		for len(rest) > 0 {
			child, consumed, err := parseDER(rest)
			if err != nil {
				return nil, 0, err
			}
			node.children = append(node.children, child)
			rest = rest[consumed:]
		}
	}
	return node, pos + length, nil
}

// isContext — узел контекстного тега [n].
func (n *derNode) isContext(tag uint64) bool {
	return n.class == classContext && n.tag == tag
}

// findContext — найти в children первый контекстный узел [tag].
func (n *derNode) findContext(tag uint64) *derNode {
	for _, c := range n.children {
		if c.isContext(tag) {
			return c
		}
	}
	return nil
}

// firstChild — единственный дочерний узел (EXPLICIT-обёртка).
func (n *derNode) firstChild() *derNode {
	if len(n.children) > 0 {
		return n.children[0]
	}
	return nil
}

// walk — обойти всё поддерево (включая сам узел).
func (n *derNode) walk(fn func(*derNode)) {
	fn(n)
	for _, c := range n.children {
		c.walk(fn)
	}
}

// findAuthorizationTag — найти контекстный тег [n] в softwareEnforced или
// teeEnforced (nil-списки допустимы).
//
// Полевой баг CI #96: [709] attestationApplicationId на РЕАЛЬНЫХ устройствах
// живёт в softwareEnforced — имя пакета и дайджесты подписи APK передаёт
// Keystore в userspace, TEE лишь записывает blobs (документация Android
// «Key Attestation»: attestationApplicationId — software-enforced). Поиск
// только в teeEnforced давал пустой kd.Packages на живом телефоне →
// 403 apk_package_mismatch, хотя синтетические фикстуры ([709] в
// teeEnforced) были зелёными. Ищем в обоих списках.
func findAuthorizationTag(software, teeList *derNode, tag uint64) *derNode {
	for _, list := range []*derNode{software, teeList} {
		if list == nil {
			continue
		}
		if n := list.findContext(tag); n != nil {
			return n
		}
	}
	return nil
}
