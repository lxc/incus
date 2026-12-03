package migration

import (
	"errors"
	"fmt"
	"io"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	internalIO "github.com/lxc/incus/v7/internal/io"
)

// MessageMaxSize is the maximum size of a single migration protocol message.
const MessageMaxSize = 32 * 1024 * 1024

// ProtoRecv gets a protobuf message from a websocket.
func ProtoRecv(ws *websocket.Conn, msg proto.Message) error {
	buf, err := protoRecvRaw(ws)
	if err != nil {
		return err
	}

	return proto.Unmarshal(buf, msg)
}

// protoRecvRaw reads the raw bytes of a single binary message from a websocket.
func protoRecvRaw(ws *websocket.Conn) ([]byte, error) {
	if ws == nil {
		return nil, errors.New("Empty websocket connection")
	}

	mt, r, err := ws.NextReader()
	if err != nil {
		return nil, err
	}

	if mt != websocket.BinaryMessage {
		return nil, errors.New("Only binary messages allowed")
	}

	return ReadMessage(r)
}

// ReadMessage reads a whole message, bounding its size as the peer isn't trusted.
func ReadMessage(r io.Reader) ([]byte, error) {
	buf, err := io.ReadAll(io.LimitReader(r, MessageMaxSize+1))
	if err != nil {
		return nil, err
	}

	if len(buf) > MessageMaxSize {
		return nil, fmt.Errorf("Migration message exceeds the maximum size of %d bytes", MessageMaxSize)
	}

	return buf, nil
}

// ProtoRecvHeader acts like ProtoRecv but knows to expect a header and validates it for errors.
func ProtoRecvHeader(ws *websocket.Conn, msg proto.Message) error {
	buf, err := protoRecvRaw(ws)
	if err != nil {
		return err
	}

	// Check whether the peer actually sent a control failure message. A genuine
	// header never carries field 2 as a length-delimited value, so a non-empty
	// message field unambiguously identifies a MigrationControl failure.
	control := MigrationControl{}
	err = proto.Unmarshal(buf, &control)
	if err == nil && !control.GetSuccess() && control.GetMessage() != "" {
		return errors.New(control.GetMessage())
	}

	return proto.Unmarshal(buf, msg)
}

// ProtoSend sends a protobuf message over a websocket.
func ProtoSend(ws *websocket.Conn, msg proto.Message) error {
	if ws == nil {
		return errors.New("Empty websocket connection")
	}

	data, err := proto.Marshal(msg)
	if err != nil {
		return err
	}

	w, err := ws.NextWriter(websocket.BinaryMessage)
	if err != nil {
		return err
	}

	err = internalIO.WriteAll(w, data)
	if err != nil {
		_ = w.Close()
		return err
	}

	return w.Close()
}

// ProtoSendControl sends a migration control message over a websocket.
func ProtoSendControl(ws *websocket.Conn, err error) {
	message := ""
	if err != nil {
		message = err.Error()
	}

	msg := MigrationControl{
		Success: new(err == nil),
		Message: new(message),
	}

	_ = ProtoSend(ws, &msg)
}
