package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

func TestRequireLoopback(t *testing.T) {
	for _, address := range []string{"127.0.0.1:8080", "[::1]:8080"} {
		if err := requireLoopback(address); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, address := range []string{":8080", "0.0.0.0:8080", "192.168.1.1:8080", "localhost:8080", "127.0.0.1"} {
		if err := requireLoopback(address); err == nil {
			t.Errorf("accepted %q", address)
		}
	}
}

// Exercise real HTTP SDP exchange and bidirectional reliable data channels.
// No external STUN/TURN server, internet connection, or credentials are needed.
func TestLoopbackDataChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	newPeer := func() *webrtc.PeerConnection {
		settings := webrtc.SettingEngine{}
		settings.SetIncludeLoopbackCandidate(true)
		settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pc.Close() })
		return pc
	}
	offerer, answerer := newPeer(), newPeer()
	receivedOfferer := make(chan []byte, 1)
	receivedAnswerer := make(chan []byte, 1)
	opened := make(chan struct{}, 1)
	answerer.OnDataChannel(func(dc *webrtc.DataChannel) {
		dc.OnMessage(func(message webrtc.DataChannelMessage) {
			receivedAnswerer <- message.Data
			if err := dc.Send(message.Data); err != nil {
				t.Errorf("echo: %v", err)
			}
		})
	})
	dc, err := offerer.CreateDataChannel("test", nil)
	if err != nil {
		t.Fatal(err)
	}
	dc.OnOpen(func() { opened <- struct{}{} })
	dc.OnMessage(func(message webrtc.DataChannelMessage) { receivedOfferer <- message.Data })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var offer webrtc.SessionDescription
		if err := json.NewDecoder(r.Body).Decode(&offer); err != nil {
			t.Error(err)
			http.Error(w, "decode", 400)
			return
		}
		answer, err := answerOffer(ctx, answerer, offer)
		if err != nil {
			t.Error(err)
			http.Error(w, "answer", 500)
			return
		}
		if err := json.NewEncoder(w).Encode(answer); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	if err := sendOffer(ctx, offerer, server.URL); err != nil {
		t.Fatal(err)
	}
	select {
	case <-opened:
	case <-ctx.Done():
		t.Fatal("data channel did not open")
	}
	payload := bytes.Repeat([]byte{0, 0xff, 0x1b, 'x'}, maxMessage/4)
	if err := dc.Send(payload); err != nil {
		t.Fatal(err)
	}
	for _, received := range []<-chan []byte{receivedAnswerer, receivedOfferer} {
		select {
		case got := <-received:
			if !bytes.Equal(got, payload) {
				t.Fatal("message bytes changed")
			}
		case <-ctx.Done():
			t.Fatal("message delivery timed out")
		}
	}
}
