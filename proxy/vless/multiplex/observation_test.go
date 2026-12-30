package multiplex

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/pipe"
	"github.com/xtls/xray-core/common/session"
)

type muxObservation struct {
	upload, download atomic.Int64
	state            string
	done             chan struct{}
}

func (*muxObservation) Routed(session.ConnectionRoute) {}
func (*muxObservation) Destination(net.Destination)    {}
func (o *muxObservation) AddUpload(n int64)            { o.upload.Add(n) }
func (o *muxObservation) AddDownload(n int64)          { o.download.Add(n) }
func (*muxObservation) SetDownloadDeferred(bool)       {}
func (*muxObservation) MarkBytesIncomplete()           {}
func (o *muxObservation) Finish(state string)          { o.state = state; close(o.done) }

type blockingWriter struct {
	entered chan struct{}
	release chan struct{}
}

func (w *blockingWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	buf.ReleaseMulti(mb)
	close(w.entered)
	<-w.release
	return nil
}

func TestMuxObservationWaitsForConcurrentOutput(t *testing.T) {
	downReader, downWriter := pipe.New()
	upReader, upWriter := pipe.New()
	worker := NewClientWorker(context.Background(), buf.Link{Reader: downReader, Writer: upWriter}, ClientStrategy{})
	t.Cleanup(func() {
		worker.Close()
		downWriter.Close()
		upReader.Interrupt()
	})
	input, inputWriter := pipe.New()
	t.Cleanup(func() { inputWriter.Close() })
	output := &blockingWriter{entered: make(chan struct{}), release: make(chan struct{})}
	var finished atomic.Int64
	ctx := session.ContextWithOutbounds(context.Background(), []*session.Outbound{{
		Target: net.TCPDestination(net.LocalHostIP, 80),
	}})
	s := NewSession(ctx, &buf.Link{Reader: input, Writer: output})
	s.onClose = func(string) { finished.Add(1) }
	if !worker.TryAdmit(ctx, s) {
		t.Fatal("admit rejected before worker closed")
	}
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- s.writePayload(buf.MultiBuffer{buf.FromBytes([]byte("reply"))})
	}()
	select {
	case <-output.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("output write did not start")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if finished.Load() != 0 {
		t.Fatal("finished while an output write was still active")
	}
	close(output.release)
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	if finished.Load() != 1 {
		t.Fatal("did not finish after output drained")
	}
	s.Close()
	if finished.Load() != 1 {
		t.Fatal("finished twice")
	}
}

func TestMuxObservationKeepsConcretePipeLifetimeAndPackets(t *testing.T) {
	downReader, downWriter := pipe.New()
	upReader, upWriter := pipe.New()
	worker := NewClientWorker(context.Background(), buf.Link{Reader: downReader, Writer: upWriter}, ClientStrategy{})
	t.Cleanup(func() {
		worker.Close()
		upReader.Interrupt()
		downWriter.Close()
	})
	input, inputWriter := pipe.New()
	outputReader, output := pipe.New()
	t.Cleanup(func() {
		inputWriter.Close()
		outputReader.Interrupt()
	})
	observation := &muxObservation{done: make(chan struct{})}
	handle := session.NewConnectionObservationHandle(observation, nil)
	inputWriter.SetWriteObserver(func(mb buf.MultiBuffer) { handle.AddUpload(int64(mb.Len())) })
	output.SetWriteObserver(func(mb buf.MultiBuffer) { handle.AddDownload(int64(mb.Len())) })
	destination := net.UDPDestination(net.LocalHostIP, 53)
	ctx := session.ContextWithOutbounds(context.Background(), []*session.Outbound{{Target: destination}})
	ctx = session.ContextWithConnectionObservation(ctx, handle)
	ctx = session.ContextWithTimeoutOnly(ctx, true)
	admitted := make(chan struct{})
	dispatchDone := make(chan error, 1)
	go func() {
		dispatchDone <- Dispatch(ctx, &buf.Link{Reader: input, Writer: output}, func(c context.Context, s *Session) error {
			if !worker.TryAdmit(c, s) {
				t.Fatal("dispatch failed")
			}
			close(admitted)
			return nil
		})
	}()
	select {
	case <-admitted:
	case <-time.After(5 * time.Second):
		t.Fatal("session was not admitted")
	}
	handle.Finish("closed")
	select {
	case <-observation.done:
		t.Fatal("dispatch admission ended logical flow")
	default:
	}
	if err := inputWriter.WriteMultiBuffer(buf.MultiBuffer{buf.FromBytes([]byte("query"))}); err != nil {
		t.Fatal(err)
	}
	frame, err := upReader.ReadMultiBufferTimeout(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	buf.ReleaseMulti(frame)
	source := net.UDPDestination(net.LocalHostIP, 54)
	remote := &Session{ID: 1, target: source}
	reply := buf.FromBytes([]byte("reply"))
	reply.UDP = &source
	data := buf.MultiBuffer{reply}
	frames, err := remote.encodeBatch(&data)
	if err != nil {
		t.Fatal(err)
	}
	buf.ReleaseMulti(data)
	if err := downWriter.WriteMultiBuffer(frames); err != nil {
		t.Fatal(err)
	}
	got, err := outputReader.ReadMultiBufferTimeout(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].UDP == nil || *got[0].UDP != source {
		t.Fatal("mux changed per-packet source")
	}
	buf.ReleaseMulti(got)
	select {
	case <-observation.done:
		t.Fatal("reply half ended flow")
	default:
	}
	if err := downWriter.WriteMultiBuffer(endFrame(1, false)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-observation.done:
	case <-time.After(5 * time.Second):
		t.Fatal("remote end did not finish logical flow")
	}
	if err := <-dispatchDone; err != nil {
		t.Fatal(err)
	}
	if observation.state != "closed" || observation.upload.Load() != 5 || observation.download.Load() != 5 {
		t.Fatalf("state %s, bytes %d/%d", observation.state, observation.upload.Load(), observation.download.Load())
	}
}

func TestMuxWorkerCloseDrainsObservationWithBlockedTransport(t *testing.T) {
	downReader, downWriter := pipe.New()
	upReader, upWriter := pipe.New(pipe.WithSizeLimit(0))
	t.Cleanup(func() {
		downWriter.Close()
		upReader.Interrupt()
	})
	// Fill the transport so the session's first frame cannot be written.
	if err := upWriter.WriteMultiBuffer(buf.MultiBuffer{buf.FromBytes([]byte("full"))}); err != nil {
		t.Fatal(err)
	}
	worker := NewClientWorker(context.Background(), buf.Link{Reader: downReader, Writer: upWriter}, ClientStrategy{})
	t.Cleanup(func() { worker.Close() })

	input, inputWriter := pipe.New()
	outputReader, output := pipe.New()
	t.Cleanup(func() {
		inputWriter.Close()
		outputReader.Interrupt()
	})
	read := make(chan struct{}, 1)
	input.SetReadObserver(func(buf.MultiBuffer) { read <- struct{}{} })
	if err := inputWriter.WriteMultiBuffer(buf.MultiBuffer{buf.FromBytes([]byte("query"))}); err != nil {
		t.Fatal(err)
	}
	observation := &muxObservation{done: make(chan struct{})}
	handle := session.NewConnectionObservationHandle(observation, nil)
	ctx := session.ContextWithOutbounds(context.Background(), []*session.Outbound{{
		Target: net.TCPDestination(net.LocalHostIP, 80),
	}})
	ctx = session.ContextWithConnectionObservation(ctx, handle)
	ctx = session.ContextWithTimeoutOnly(ctx, true)
	admitted := make(chan struct{})
	dispatchDone := make(chan error, 1)
	go func() {
		dispatchDone <- Dispatch(ctx, &buf.Link{Reader: input, Writer: output}, func(c context.Context, s *Session) error {
			if !worker.TryAdmit(c, s) {
				t.Fatal("dispatch failed")
			}
			close(admitted)
			return nil
		})
	}()
	select {
	case <-admitted:
	case <-time.After(5 * time.Second):
		t.Fatal("session was not admitted")
	}
	handle.Finish("closed")
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not read input")
	}
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-observation.done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker close left the transport write and observation alive")
	}
	if err := <-dispatchDone; err != nil {
		t.Fatal(err)
	}
	if observation.state != "interrupted" {
		t.Fatalf("state %s, want interrupted", observation.state)
	}
}
