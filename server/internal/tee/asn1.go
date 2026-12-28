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

// findAuthorizationTagLoc — найти контекстный тег [n] в softwareEnforced
// или teeEnforced; второй результат — ГДЕ найдено («softwareEnforced» /
// «teeEnforced» / «») — для debug-логов: реальное размещение [709]
// attestationApplicationId различается между устройствами/версиями KeyMint
// (полевой баг CI #96: искали только в teeEnforced — пустой Packages на
// живом телефоне).
func findAuthorizationTagLoc(software, teeList *derNode, tag uint64) (*derNode, string) {
	for _, l := range [...]struct {
		list *derNode
		name string
	}{{software, "softwareEnforced"}, {teeList, "teeEnforced"}} {
		if l.list == nil {
			continue
		}
		if n := l.list.findContext(tag); n != nil {
			return n, l.name
		}
	}
	return nil, ""
}

// findAuthorizationTag — обёртка findAuthorizationTagLoc без указания места
// (nil-списки допустимы).
func findAuthorizationTag(software, teeList *derNode, tag uint64) *derNode {
	n, _ := findAuthorizationTagLoc(software, teeList, tag)
	return n
}

// derTLVBytes — пересобрать TLV из готового содержимого: идентификатор id
// (например 0x30 для universal SEQUENCE) + DER-длина + content. Нужен для
// нестандартной обёртки [709] EXPLICIT SEQUENCE (attestationAppIDBytes).
func derTLVBytes(id byte, content []byte) []byte {
	out := []byte{id}
	if n := len(content); n < 0x80 {
		out = append(out, byte(n))
	} else {
		var b []byte
		for v := n; v > 0; v >>= 8 {
			b = append([]byte{byte(v)}, b...)
		}
		out = append(out, byte(0x80|len(b)))
		out = append(out, b...)
	}
	return append(out, content...)
}
