package main

/*
 * A websocket helper for the security regression suite. It connects to the
 * given Incus operation websockets with their secrets and acts as a migration
 * peer on the first one. It either sends a single binary message of the
 * requested size, so the suite can assert the daemon's bound on migration
 * protocol messages, or with offer=NAME it offers a volume carrying a snapshot
 * of that name, so the suite can assert how the daemon treats the name. With
 * index=SIZE it negotiates the index header and sends one of that size on the
 * second websocket, so the suite can assert the daemon's bound on it.
 */

import (
	"crypto/tls"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/lxc/incus/v7/internal/migration"
)

func main() {
	err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// offer returns a migration header offering a volume with a single snapshot.
func offer(snapshot string) ([]byte, error) {
	header := &migration.MigrationHeader{
		Fs: migration.MigrationFSType_RSYNC.Enum(),
		RsyncFeatures: &migration.RsyncFeatures{
			Xattrs:        proto.Bool(true),
			Delete:        proto.Bool(true),
			Compress:      proto.Bool(true),
			Bidirectional: proto.Bool(true),
		},
		SnapshotNames: []string{snapshot},
		Snapshots: []*migration.Snapshot{{
			Name:         proto.String(snapshot),
			Ephemeral:    proto.Bool(false),
			Architecture: proto.Int32(0),
			Stateful:     proto.Bool(false),
		}},
	}

	return proto.Marshal(header)
}

// indexOffer returns the smallest migration header negotiating the index header.
func indexOffer() ([]byte, error) {
	header := &migration.MigrationHeader{
		Fs:                 migration.MigrationFSType_RSYNC.Enum(),
		IndexHeaderVersion: proto.Uint32(1),
	}

	return proto.Marshal(header)
}

// sendIndex waits for the target's response and sends an index header frame of the given size.
func sendIndex(control *websocket.Conn, fs *websocket.Conn, size int) error {
	_ = control.SetReadDeadline(time.Now().Add(30 * time.Second))

	_, buf, err := control.ReadMessage()
	if err != nil {
		return fmt.Errorf("Failed reading the migration response: %w", err)
	}

	resp := &migration.MigrationHeader{}

	err = proto.Unmarshal(buf, resp)
	if err != nil {
		return fmt.Errorf("Failed decoding the migration response: %w", err)
	}

	if resp.GetIndexHeaderVersion() == 0 {
		return fmt.Errorf("The target did not negotiate the index header")
	}

	// The daemon hangs up on an oversized frame, so the writes may fail.
	_ = fs.SetWriteDeadline(time.Now().Add(60 * time.Second))
	_ = fs.WriteMessage(websocket.BinaryMessage, make([]byte, size))

	// A text message ends the frame.
	_ = fs.WriteMessage(websocket.TextMessage, []byte{})

	return nil
}

func run(args []string) error {
	if len(args) < 3 {
		return fmt.Errorf("Usage: secreg-ws <operation URL> <size>|offer=<snapshot>|index=<size> <secret>...")
	}

	var err error
	var msg []byte

	// A size gets a single reply at most, an offer is followed until the daemon hangs up.
	replies := 1
	timeout := 30 * time.Second

	snapshot, isOffer := strings.CutPrefix(args[1], "offer=")
	indexArg, isIndex := strings.CutPrefix(args[1], "index=")
	indexSize := 0

	if isIndex {
		if len(args) < 4 {
			return fmt.Errorf("The index header needs the control and filesystem secrets")
		}

		replies = -1
		timeout = 10 * time.Second

		indexSize, err = strconv.Atoi(indexArg)
		if err != nil {
			return err
		}

		msg, err = indexOffer()
		if err != nil {
			return err
		}
	} else if isOffer {
		replies = -1
		timeout = 10 * time.Second

		msg, err = offer(snapshot)
		if err != nil {
			return err
		}
	} else {
		var size int

		size, err = strconv.Atoi(args[1])
		if err != nil {
			return err
		}

		msg = make([]byte, size)
	}

	dialer := websocket.Dialer{
		TLSClientConfig:  &tls.Config{InsecureSkipVerify: true},
		HandshakeTimeout: 30 * time.Second,
	}

	// The sink waits for every connection before reading, so connect them all.
	conns := make([]*websocket.Conn, 0, len(args)-2)

	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()

	for _, secret := range args[2:] {
		conn, _, err := dialer.Dial(fmt.Sprintf("%s?secret=%s", args[0], secret), nil)
		if err != nil {
			return fmt.Errorf("Failed connecting with secret %q: %w", secret, err)
		}

		conns = append(conns, conn)
	}

	err = conns[0].WriteMessage(websocket.BinaryMessage, msg)
	if err != nil {
		return err
	}

	if isIndex {
		err = sendIndex(conns[0], conns[1], indexSize)
		if err != nil {
			return err
		}
	}

	// Give the daemon a moment to act on the message.
	_ = conns[0].SetReadDeadline(time.Now().Add(timeout))
	for i := 0; i != replies; i++ {
		_, _, err = conns[0].ReadMessage()
		if err != nil {
			break
		}
	}

	return nil
}
