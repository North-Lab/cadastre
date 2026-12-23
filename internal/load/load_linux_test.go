package load

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

var address = netip.MustParseAddr("192.0.2.7")

// startServer answers one query after the other, with 192.0.2.7 unless answer
// changes the response. It sends nothing for a nil response.
func startServer(t *testing.T, answer func(count int, response []byte) []byte) string {
	t.Helper()
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socket.(*net.UDPConn).SetReadBuffer(bufferSize)
	t.Cleanup(func() { socket.Close() })
	go func() {
		buffer := make([]byte, 512)
		for count := 0; ; count++ {
			n, from, err := socket.ReadFrom(buffer)
			if err != nil {
				return
			}
			response := append([]byte{}, buffer[:n]...)
			response[2] |= 0x80
			binary.BigEndian.PutUint16(response[6:], 1)
			response = append(response, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
			response = append(response, address.AsSlice()...)
			if response = answer(count, response); response != nil {
				socket.WriteTo(response, from)
			}
		}
	}()
	return socket.LocalAddr().String()
}

func correctly(_ int, response []byte) []byte { return response }

func questions(t *testing.T) []Question {
	t.Helper()
	var all []Question
	for _, name := range []string{"a.example.", "b.example.", "c.example."} {
		q, err := NewQuestion(name, address)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, q)
	}
	return all
}

func TestEveryAnswerIsCounted(t *testing.T) {
	t.Parallel()
	server := startServer(t, correctly)
	steady, err := Steadily(t.Context(), server, questions(t), 2000, 250*time.Millisecond)
	if err != nil || steady.Asked != 500 || steady.Answered() != 500 {
		t.Errorf("steadily: %v, %s", err, steady)
	}
	if rate := steady.Rate(); rate > 2010 {
		t.Errorf("asked 2000 times a second, and got %.0f answers a second", rate)
	}
	const many = 5000
	flat, err := AtOnce(t.Context(), server, questions(t), many, 8)
	if err != nil || flat.Asked != many || flat.Answered() != many {
		t.Errorf("at once: %v, %s", err, flat)
	}
}

func TestMissingAndWrongAnswersAreNoAnswers(t *testing.T) {
	t.Parallel()
	faulty := func(count int, response []byte) []byte {
		switch count {
		case 3:
			return nil
		case 5:
			response[len(response)-1]++
		case 7:
			response[3] |= 2
		}
		return response
	}
	for how, ask := range map[string]func(server string) (Result, error){
		"steadily": func(server string) (Result, error) {
			return Steadily(t.Context(), server, questions(t), 1000, 100*time.Millisecond)
		},
		"at once": func(server string) (Result, error) {
			return AtOnce(t.Context(), server, questions(t), 100, 8)
		},
	} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r, err := ask(startServer(t, faulty))
			if err != nil || r.Asked != 100 || r.Lost != 1 || r.Wrong != 2 || r.Answered() != 97 {
				t.Errorf("%v, %s", err, r)
			}
		})
	}
}

func TestAServerThatStopsIsAnErrorAndNotLostAnswers(t *testing.T) {
	t.Parallel()
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	// Fewer questions follow than there are sockets, so only reading can show that they were refused.
	const asked, received = 100, 90
	go func() {
		defer socket.Close()
		for range received {
			if _, _, err := socket.ReadFrom(make([]byte, 512)); err != nil {
				return
			}
		}
	}()
	if r, err := Steadily(t.Context(), socket.LocalAddr().String(), questions(t), 1000, asked*time.Millisecond); !errors.Is(err, unix.ECONNREFUSED) {
		t.Errorf("%v, %s", err, r)
	}
}

func TestAPauseOfTheServerDelaysEveryQuestionThatWasDue(t *testing.T) {
	t.Parallel()
	const pause = 200 * time.Millisecond
	server := startServer(t, func(count int, response []byte) []byte {
		if count == 100 {
			time.Sleep(pause)
		}
		return response
	})
	r, err := Steadily(t.Context(), server, questions(t), 1000, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	// 200 of the 500 questions were due in the pause, and half of those waited for half of it.
	if r.Within(1) < pause || r.Within(.85) < pause/2 {
		t.Errorf("the pause is hidden: %s", r)
	}
}

func TestAskingEndsWithItsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	server := startServer(t, func(count int, response []byte) []byte {
		if count == 10 {
			cancel()
		}
		return response
	})
	if r, err := Steadily(ctx, server, questions(t), 1000, time.Minute); !errors.Is(err, context.Canceled) || r.Asked > 1000 {
		t.Errorf("%v, %s", err, r)
	}
}
