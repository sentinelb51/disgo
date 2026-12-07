package gateway

import (
	"bytes"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync/atomic"

	"github.com/disgoorg/json/v2"
	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zlib"
	"github.com/klauspost/compress/zstd"
)

// CompressionType defines the compression mechanism to use for a gateway connection.
//
// See: https://discord.com/developers/docs/events/gateway#encoding-and-compression
type CompressionType string

// Compression types.
const (
	// CompressionNone disables compression.
	CompressionNone CompressionType = ""
	// CompressionZlibPayload enables payload compression, which compresses some events sent by Discord using zlib.
	//
	// See: https://discord.com/developers/docs/events/gateway#payload-compression
	CompressionZlibPayload CompressionType = "zlib-payload"
	// CompressionZlibStream enables zlib-stream transport compression, which compresses all packets sent by Discord.
	//
	// See: https://discord.com/developers/docs/events/gateway#zlib-stream
	CompressionZlibStream CompressionType = "zlib-stream"
	// CompressionZstdStream enables zstd-stream transport compression, which compresses all packets sent by Discord.
	//
	// See: https://discord.com/developers/docs/events/gateway#zstd-stream
	CompressionZstdStream CompressionType = "zstd-stream"
)

// decodeOptions are encoding/json's, but for its legacy errors, which validate a whole value before decoding it:
// a second pass over every frame, to keep a malformed one from half filling a Message nothing then reads
var decodeOptions = jsonv2.JoinOptions(jsonv1.DefaultOptionsV1(), jsonv1.ReportErrorsWithLegacySemantics(false))

// IsStreamCompression returns whether the compression affects the whole stream.
func (t CompressionType) IsStreamCompression() bool {
	return t == CompressionZstdStream || t == CompressionZlibStream
}

// IsPayloadCompression returns whether the compression affects only payloads.
func (t CompressionType) IsPayloadCompression() bool {
	return t == CompressionZlibPayload
}

// String returns the CompressionType as a string, or "none" for [CompressionNone].
func (t CompressionType) String() string {
	if t == CompressionNone {
		return "none"
	}
	return string(t)
}

// newTransport makes the transport for typ. keepRaw keeps each frame's data as Message.RawD, for EventRaw
func newTransport(typ CompressionType, conn *websocket.Conn, logger *slog.Logger, keepRaw bool) transport {
	switch typ {
	case CompressionZlibStream:
		return newZlibStreamTransport(conn, logger, keepRaw)
	case CompressionZstdStream:
		return newZstdStreamTransport(conn, logger, keepRaw)
	default:
		// zlibPayloadTransport supports both compressed (using zlib)
		// and uncompressed payloads
		//
		// The identify payload will state whether (some) payloads
		// will be compressed or not
		return newZlibPayloadTransport(conn, logger, keepRaw)
	}
}

var syncFlush = []byte{0x00, 0x00, 0xff, 0xff}

// transport is an abstraction over the underlying websocket connection to handle payload decompression.
//
//   - [zstdStreamTransport]: for connections using zstd-stream compression.
//   - [zlibStreamTransport]: for connections using zlib-stream compression.
//   - [zlibPayloadTransport]: for connections using zlib payload compression or no compression.
type transport interface {
	// ReceiveMessage returns the complete received [Message]. Message will be nil, with no error, if its data failed to parse
	ReceiveMessage() (*Message, error)
	// WriteMessage writes a byte message to the underlying connection
	WriteMessage(message Message) error
	// WriteClose writes a close message to the underlying connection
	WriteClose(code int, message string) error
	// Close will free all resources and close the underlying connection
	Close() error
}

type baseTransport struct {
	conn   *websocket.Conn
	logger *slog.Logger

	// decoder is reset for each message, keeping the buffer the last one grew. Only the listen goroutine reads
	decoder *jsontext.Decoder
	// keepRaw keeps each frame's data as Message.RawD, which costs a second read of it
	keepRaw bool

	closed atomic.Bool
}

// closeConn closes the underlying connection. websocket.Conn keeps returning frames it already
// buffered after being closed, so ReceiveMessage has to check closed to stop delivering them.
func (t *baseTransport) closeConn() error {
	t.closed.Store(true)
	return t.conn.Close()
}

func (t *baseTransport) parseMessage(r io.Reader) (*Message, error) {
	if t.logger.Enabled(context.Background(), slog.LevelDebug) {
		buff := new(bytes.Buffer)
		r = io.TeeReader(r, buff)
		// This might seem a bit weird, but it's done such that it will print the
		// same data that the json decoder used, as not all data will end with an EOF
		defer func() {
			if buff.Len() > 0 {
				t.logger.Debug("received gateway message", slog.String("data", buff.String()))
			}
		}()
	}

	// One decoder for every message, where json.NewDecoder grew a fresh buffer to the frame's size each time.
	// A bytes.Buffer is hidden from jsontext, as json.NewDecoder hides it
	if _, ok := r.(*bytes.Buffer); ok {
		r = struct{ io.Reader }{r}
	}
	if t.decoder == nil {
		t.decoder = jsontext.NewDecoder(r, decodeOptions)
	} else {
		t.decoder.Reset(r, decodeOptions)
	}

	var message Message
	err := message.decode(t.decoder, t.keepRaw)
	if err != nil {
		t.logger.Error("error while parsing gateway message", slog.Any("err", err))
		// The frame was read whole and only its data didn't decode (a channel type this version doesn't know, say):
		// skip it. As an error it would drop the connection, and the resume would replay the same frame
		var dataErr *messageDataError
		if errors.As(err, &dataErr) {
			return nil, nil
		}
		return nil, err
	}

	return &message, nil
}

func (t *baseTransport) WriteMessage(message Message) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}

	if t.logger.Enabled(context.Background(), slog.LevelDebug) {
		t.logger.Debug("sending gateway message", slog.String("data", string(data)))
	}
	return t.conn.WriteMessage(websocket.TextMessage, data)
}

func (t *baseTransport) WriteClose(code int, message string) error {
	return t.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(code, message))
}

// pipeBuffer acts like a buffered pipe: it will return all the stored information, but
// avoid sending an EOF, as there can be more information still to come.
//
// It is important we don't embed bytes.Buffer, otherwise certain libs (ie, compress/zstd)
// will try to optimize the decompression using the .Bytes() and .Len() methods available
// in bytes.Buffer, making it impossible for us to prevent reporting an EOF.
type pipeBuffer struct{ buffer bytes.Buffer }

// Read reads the next len(p) bytes from the buffer or until the buffer
// is drained. The return value n is the number of bytes read; err is always nil.
func (r *pipeBuffer) Read(p []byte) (int, error) {
	n, err := r.buffer.Read(p)
	if err == io.EOF {
		return n, nil
	}
	return n, err
}

// fill appends what r reads until EOF, straight into the buffer's storage, and reports whether it ended in
// suffix. Not named ReadFrom, so the inflaters see nothing of bytes.Buffer in it
func (r *pipeBuffer) fill(from io.Reader, suffix []byte) (bool, error) {
	n, err := r.buffer.ReadFrom(from)
	if err != nil {
		return false, err
	}
	return n >= int64(len(suffix)) && bytes.HasSuffix(r.buffer.Bytes(), suffix), nil
}

// Reset resets the buffer to be empty, but it retains the underlying
// storage for use by future writes.
func (r *pipeBuffer) Reset() {
	r.buffer.Reset()
}

// zstdStreamTransport implements zstd-stream compression.
// See: https://discord.com/developers/docs/events/gateway#zstd-stream
type zstdStreamTransport struct {
	baseTransport

	inflator *zstd.Decoder
	buffer   *pipeBuffer
}

func newZstdStreamTransport(conn *websocket.Conn, logger *slog.Logger, keepRaw bool) *zstdStreamTransport {
	return &zstdStreamTransport{
		baseTransport: baseTransport{
			conn:    conn,
			logger:  logger,
			keepRaw: keepRaw,
		},
		buffer: new(pipeBuffer),
	}
}

func (t *zstdStreamTransport) ReceiveMessage() (*Message, error) {
	mt, r, err := t.conn.NextReader()
	if err != nil {
		return nil, err
	}
	if t.closed.Load() {
		return nil, net.ErrClosed
	}

	if mt != websocket.BinaryMessage {
		return nil, fmt.Errorf("expected binary message, received %d", mt)
	}

	// Read straight into the buffer: ReadMessage read each into a slice of its own first
	if _, err = t.buffer.fill(r, nil); err != nil {
		t.buffer.Reset()
		return nil, err
	}

	if t.inflator == nil {
		t.inflator, err = zstd.NewReader(t.buffer, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}
	}

	defer t.buffer.Reset()
	return t.parseMessage(t.inflator)
}

func (t *zstdStreamTransport) Close() error {
	// Only the connection: the buffer and the decoder belong to the read loop, which may be in the middle of using
	// them, and which returns on the closed connection. Closing the decoder is a nil dereference inside it, and
	// resetting the buffer under it a data race. Nothing leaks: WithDecoderConcurrency(1) above means the decoder
	// runs synchronously with no goroutines of its own, so both are ordinary garbage with the transport.
	return t.closeConn()
}

// zlibStreamTransport implements zlib-stream compression.
// See: https://discord.com/developers/docs/events/gateway#zlib-stream
type zlibStreamTransport struct {
	baseTransport

	inflator io.ReadCloser
	buffer   *pipeBuffer
}

func newZlibStreamTransport(conn *websocket.Conn, logger *slog.Logger, keepRaw bool) *zlibStreamTransport {
	return &zlibStreamTransport{
		baseTransport: baseTransport{
			conn:    conn,
			logger:  logger,
			keepRaw: keepRaw,
		},
		buffer: new(pipeBuffer),
	}
}

func (t *zlibStreamTransport) ReceiveMessage() (*Message, error) {
	for {
		mt, r, err := t.conn.NextReader()
		if err != nil {
			t.buffer.Reset()
			return nil, err
		}
		if t.closed.Load() {
			return nil, net.ErrClosed
		}
		if mt != websocket.BinaryMessage {
			return nil, fmt.Errorf("expected binary message, received %d", mt)
		}

		// Read straight into the buffer: ReadMessage read each into a slice of its own first
		end, err := t.buffer.fill(r, syncFlush)
		if err != nil {
			t.buffer.Reset()
			return nil, err
		}
		if end {
			break
		}
	}

	if t.inflator == nil {
		var err error

		t.inflator, err = zlib.NewReader(t.buffer)
		if err != nil {
			return nil, err
		}
	}

	defer t.buffer.Reset()
	return t.parseMessage(t.inflator)
}

func (t *zlibStreamTransport) Close() error {
	// Same as the zstd transport: only the connection, so nothing touches state the read loop may still be using.
	// zlib's reader holds no goroutines either.
	return t.closeConn()
}

// zlibPayloadTransport implements both no compression and payload zlib compression.
// See: https://discord.com/developers/docs/events/gateway#payload-compression
type zlibPayloadTransport struct {
	baseTransport
}

func newZlibPayloadTransport(conn *websocket.Conn, logger *slog.Logger, keepRaw bool) *zlibPayloadTransport {
	return &zlibPayloadTransport{
		baseTransport: baseTransport{
			conn:    conn,
			logger:  logger,
			keepRaw: keepRaw,
		},
	}
}

func (t *zlibPayloadTransport) ReceiveMessage() (*Message, error) {
	mt, r, err := t.conn.NextReader()
	if err != nil {
		return nil, err
	}
	if t.closed.Load() {
		return nil, net.ErrClosed
	}

	if mt == websocket.BinaryMessage {
		reader, err := zlib.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("failed to decompress zlib: %w", err)
		}
		defer func() {
			_ = reader.Close()
		}()
		r = reader
	}

	return t.parseMessage(r)
}

func (t *zlibPayloadTransport) Close() error {
	return t.closeConn()
}
