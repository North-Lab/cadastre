// Package load asks a DNS server many questions over UDP, and measures how fast
// and how well it answers them.
package load

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

const (
	// sockets is how many clients there seem to be.
	sockets = 16
	// mostSteady is how many questions the sockets have different IDs for.
	mostSteady = sockets << 16
	// patience is how long an answer can take before it counts as lost.
	patience      = 2 * time.Second
	bufferSize    = 4 << 20
	headerSize    = 12
	largestAnswer = 4096
)

// Question asks for the IPv4 address of a name.
type Question struct {
	packet []byte
	want   [4]byte
}

func NewQuestion(name string, want netip.Addr) (Question, error) {
	parsed, err := dnsmessage.NewName(name)
	if err != nil {
		return Question{}, err
	}
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: parsed, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}},
	}
	packet, err := m.Pack()
	return Question{packet, want.As4()}, err
}

func (q Question) withID(id uint16) []byte {
	packet := slices.Clone(q.packet)
	binary.BigEndian.PutUint16(packet, id)
	return packet
}

// isAnsweredBy relies on the address being the last thing in the answer.
func (q Question) isAnsweredBy(response []byte) bool {
	const isResponse, codeMask = 0x80, 0x0f
	return len(response) >= len(q.packet)+4 && response[2]&isResponse != 0 && response[3]&codeMask == 0 &&
		slices.Equal(response[headerSize:len(q.packet)], q.packet[headerSize:]) && [4]byte(response[len(response)-4:]) == q.want
}

// Result is what came of the questions. Its latencies are only of those with the right answer.
type Result struct {
	Asked, Wrong, Lost int
	Elapsed            time.Duration
	latencies          []time.Duration
}

func (r Result) Answered() int { return len(r.latencies) }

// Rate is in answers per second.
func (r Result) Rate() float64 { return float64(r.Answered()) / r.Elapsed.Seconds() }

// Within returns the time in which this share of the answers came, such as 0.99.
func (r Result) Within(share float64) time.Duration {
	if len(r.latencies) == 0 {
		return 0
	}
	return r.latencies[min(int(share*float64(len(r.latencies))), len(r.latencies)-1)]
}

func (r Result) String() string {
	within := func(share float64) time.Duration { return r.Within(share).Round(time.Microsecond) }
	return fmt.Sprintf("%.0f answers/s, median %s, 99%% within %s, 99.9%% within %s, slowest %s, %d of %d lost, %d wrong",
		r.Rate(), within(.5), within(.99), within(.999), within(1), r.Lost, r.Asked, r.Wrong)
}

// asked is one question that was sent, or will be.
type asked struct {
	question Question
	due      time.Time
	// took is negative for a wrong answer, and zero until there is one.
	took atomic.Int64
}

func (a *asked) answer(response []byte, at time.Time) {
	took := max(at.Sub(a.due), 1)
	if !a.question.isAnsweredBy(response) {
		took = -1
	}
	a.took.CompareAndSwap(0, int64(took))
}

// Steadily asks at a fixed rate, whether or not the server keeps up. A latency
// counts from when the question was due, so that one slow answer cannot hide by
// delaying the questions after it.
func Steadily(ctx context.Context, server string, questions []Question, rate int, duration time.Duration) (Result, error) {
	count := int(float64(rate) * duration.Seconds())
	if count > mostSteady {
		return Result{}, fmt.Errorf("%d questions are more than the %d that have an ID of their own", count, mostSteady)
	}
	connections, err := dial(server, sockets)
	if err != nil {
		return Result{}, err
	}
	defer closeAll(connections)
	all := make([]asked, count)
	started := time.Now()
	for i := range all {
		all[i].question = questions[i%len(questions)]
		all[i].due = started.Add(time.Duration(i) * time.Second / time.Duration(rate))
	}
	var receiving errgroup.Group
	for i, c := range connections {
		receiving.Go(func() error { return receive(c, i, all) })
	}
	sent, err := send(ctx, connections, all)
	elapsed := time.Since(started)
	for end := time.Now().Add(patience); answered(all) < sent && time.Now().Before(end); {
		time.Sleep(patience / 100)
	}
	for _, c := range connections {
		c.SetReadDeadline(time.Now())
	}
	return summarize(all[:sent], elapsed), errors.Join(err, receiving.Wait())
}

func answered(all []asked) (count int) {
	for i := range all {
		if all[i].took.Load() != 0 {
			count++
		}
	}
	return count
}

// send has a thread of its own, because Go rounds short sleeps up to a millisecond.
func send(ctx context.Context, connections []*net.UDPConn, all []asked) (sent int, err error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for i := range all {
		if wait := time.Until(all[i].due); wait > 0 {
			pause := unix.NsecToTimespec(int64(wait))
			unix.Nanosleep(&pause, nil)
		}
		if ctx.Err() != nil {
			return i, ctx.Err()
		}
		if _, err := connections[i%sockets].Write(all[i].question.withID(uint16(i / sockets))); err != nil {
			return i, err
		}
	}
	return len(all), nil
}

// receive ends without an error at the deadline of the connection.
func receive(c *net.UDPConn, socket int, all []asked) error {
	buffer := make([]byte, largestAnswer)
	for {
		n, err := c.Read(buffer)
		now := time.Now()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil
		}
		if err != nil {
			return err
		}
		if n < headerSize {
			continue
		}
		if i := int(binary.BigEndian.Uint16(buffer))*sockets + socket; i < len(all) {
			all[i].answer(buffer[:n], now)
		}
	}
}

// AtOnce asks as fast as the server answers, with so many questions open all the time.
func AtOnce(ctx context.Context, server string, questions []Question, count, open int) (Result, error) {
	connections, err := dial(server, open)
	if err != nil {
		return Result{}, err
	}
	defer closeAll(connections)
	all := make([]asked, count)
	var next atomic.Int64
	var asking errgroup.Group
	started := time.Now()
	for _, c := range connections {
		asking.Go(func() error {
			for {
				i := int(next.Add(1)) - 1
				if i >= count {
					return nil
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				all[i].question = questions[i%len(questions)]
				if err := all[i].ask(c, uint16(i)); err != nil {
					return err
				}
			}
		})
	}
	err = asking.Wait()
	return summarize(all[:min(int(next.Load()), count)], time.Since(started)), err
}

// ask leaves the question without an answer if there is none in time.
func (a *asked) ask(c *net.UDPConn, id uint16) error {
	a.due = time.Now()
	c.SetReadDeadline(a.due.Add(patience))
	if _, err := c.Write(a.question.withID(id)); err != nil {
		return err
	}
	buffer := make([]byte, largestAnswer)
	for {
		n, err := c.Read(buffer)
		switch {
		case errors.Is(err, os.ErrDeadlineExceeded):
			return nil
		case err != nil:
			return err
		case n >= headerSize && binary.BigEndian.Uint16(buffer) == id:
			a.answer(buffer[:n], time.Now())
			return nil
		}
	}
}

func dial(server string, count int) (connections []*net.UDPConn, err error) {
	for range count {
		c, err := net.Dial("udp", server)
		if err != nil {
			closeAll(connections)
			return nil, err
		}
		udp := c.(*net.UDPConn)
		if err := udp.SetReadBuffer(bufferSize); err != nil {
			closeAll(append(connections, udp))
			return nil, err
		}
		connections = append(connections, udp)
	}
	return connections, nil
}

func closeAll(connections []*net.UDPConn) {
	for _, c := range connections {
		c.Close()
	}
}

func summarize(all []asked, elapsed time.Duration) Result {
	r := Result{Asked: len(all), Elapsed: elapsed}
	for i := range all {
		switch took := all[i].took.Load(); {
		case took > 0:
			r.latencies = append(r.latencies, time.Duration(took))
		case took < 0:
			r.Wrong++
		default:
			r.Lost++
		}
	}
	slices.Sort(r.latencies)
	return r
}
