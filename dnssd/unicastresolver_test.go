package dnssd_test

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	. "github.com/dogmatiq/dissolve/dnssd"
	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Context("UnicastResolver", func() {
	var (
		ctx                             context.Context
		cancel                          context.CancelFunc
		instanceA, instanceB, instanceC ServiceInstance
		server                          *UnicastServer
		serverResult                    chan error
		resolver                        *UnicastResolver
	)

	BeforeEach(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)

		instanceA = ServiceInstance{
			ServiceInstanceName: ServiceInstanceName{
				Name:        "Instance A",
				ServiceType: "_http._tcp",
				Domain:      "example.org",
			},
			TargetHost: "a.example.com",
			TargetPort: 12345,
			Priority:   10,
			Weight:     20,
			Attributes: AttributeCollection{
				NewAttributes().
					WithPair("<key>", []byte("<instance-a>")),
			},
			TTL: DefaultTTL / 2, // Use something other than the default for LookupInstance() test
		}

		instanceB = ServiceInstance{
			ServiceInstanceName: ServiceInstanceName{
				Name:        "Instance B",
				ServiceType: "_http._tcp",
				Domain:      "example.org",
			},
			TargetHost: "b.example.com",
			TargetPort: 12345,
			Priority:   10,
			Weight:     20,
			Attributes: AttributeCollection{
				NewAttributes().
					WithPair("<key>", []byte("<instance-b0>")),
				NewAttributes().
					WithPair("<key>", []byte("<instance-b1>")),
			},
		}

		instanceC = ServiceInstance{
			ServiceInstanceName: ServiceInstanceName{
				Name:        "Instance C",
				ServiceType: "_other._udp",
				Domain:      "example.org",
			},
			TargetHost: "c.example.com",
			TargetPort: 12345,
			Priority:   10,
			Weight:     20,
		}

		server = &UnicastServer{}

		_, err := server.Advertise(
			ctx,
			instanceA,
			WithServiceSubType("_printer"),
		)
		Expect(err).ShouldNot(HaveOccurred())

		_, err = server.Advertise(
			ctx,
			instanceB,
			WithIPAddress(net.IPv4(192, 168, 20, 1)),
			WithIPAddress(net.ParseIP("fe80::1ce5:3c8b:36f:53cf")),
		)
		Expect(err).ShouldNot(HaveOccurred())

		_, err = server.Advertise(
			ctx,
			instanceC,
		)
		Expect(err).ShouldNot(HaveOccurred())

		serverResult = make(chan error, 1)

		go func() {
			serverResult <- server.Run(ctx, "udp", "127.0.0.1:65353")
		}()

		// Fudge-factor to allow the server time to start.
		time.Sleep(100 * time.Millisecond)

		resolver = &UnicastResolver{
			Config: &dns.ClientConfig{
				Servers: []string{"127.0.0.1"},
				Port:    "65353",
			},
		}
	})

	AfterEach(func() {
		cancel()
		Expect(<-serverResult).To(Equal(context.Canceled))
	})

	Describe("func EnumerateServiceTypes()", func() {
		It("returns the distinct service types advertised within the domain", func() {
			serviceTypes, err := resolver.EnumerateServiceTypes(ctx, "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(serviceTypes).To(ContainElements(
				"_http._tcp",
				"_other._udp",
			))
		})
	})

	Describe("func EnumerateInstances()", func() {
		It("returns instances of the service type that are advertised within the domain", func() {
			serviceTypes, err := resolver.EnumerateInstances(ctx, "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(serviceTypes).To(ContainElements(
				"Instance A",
				"Instance B",
			))
		})
	})

	Describe("func EnumerateInstancesBySubType()", func() {
		It("returns instances of the sub-type and service type that are advertised within the domain", func() {
			serviceTypes, err := resolver.EnumerateInstancesBySubType(ctx, "_printer", "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(serviceTypes).To(ContainElements(
				"Instance A",
			))
		})
	})

	Describe("func LookupServiceInstance()", func() {
		It("returns complete information about the service instance", func() {
			i, ok, err := resolver.LookupInstance(ctx, "Instance A", "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(ok).To(BeTrue())
			Expect(i).To(Equal(instanceA))
		})

		It("returns false if no such instance exists", func() {
			_, ok, err := resolver.LookupInstance(ctx, "Instance X", "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(ok).To(BeFalse())
		})
	})

	Context("when a response is truncated", func() {
		It("retries over TCP using the default client and returns all records", func() {
			const instanceCount = 30

			var (
				expected []string
				records  []dns.RR
				udpCalls atomic.Int32
				tcpCalls atomic.Int32
			)

			qname := AbsoluteInstanceEnumerationDomain("_http._tcp", "example.org")

			for i := range instanceCount {
				name := fmt.Sprintf("Service Instance %02d", i)
				expected = append(expected, name)
				records = append(records, &dns.PTR{
					Hdr: dns.RR_Header{
						Name:   qname,
						Rrtype: dns.TypePTR,
						Class:  dns.ClassINET,
						Ttl:    120,
					},
					Ptr: AbsoluteServiceInstanceName(name, "_http._tcp", "example.org"),
				})
			}

			buildReply := func(req *dns.Msg, truncate bool) *dns.Msg {
				res := &dns.Msg{}
				res.SetReply(req)
				res.Authoritative = true
				res.Answer = append([]dns.RR(nil), records...)
				if truncate {
					res.Truncate(dns.MinMsgSize)
				}
				return res
			}

			port, stop := startDNSServer(
				func(w dns.ResponseWriter, req *dns.Msg) {
					udpCalls.Add(1)
					res := buildReply(req, true)
					Expect(res.Truncated).To(BeTrue())
					_ = w.WriteMsg(res)
				},
				func(w dns.ResponseWriter, req *dns.Msg) {
					tcpCalls.Add(1)
					_ = w.WriteMsg(buildReply(req, false))
				},
			)
			defer stop()

			r := &UnicastResolver{
				Config: &dns.ClientConfig{
					Servers: []string{"127.0.0.1"},
					Port:    port,
				},
			}

			instances, err := r.EnumerateInstances(ctx, "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(instances).To(ConsistOf(expected))
			Expect(udpCalls.Load()).To(Equal(int32(1)))
			Expect(tcpCalls.Load()).To(Equal(int32(1)))
		})

		It("retries over TCP for LookupInstance when a response is truncated", func() {
			var (
				udpCalls atomic.Int32
				tcpCalls atomic.Int32
			)

			expected := ServiceInstance{
				ServiceInstanceName: ServiceInstanceName{
					Name:        "Instance A",
					ServiceType: "_http._tcp",
					Domain:      "example.org",
				},
				TargetHost: "a.example.com",
				TargetPort: 12345,
				Priority:   10,
				Weight:     20,
				Attributes: AttributeCollection{
					NewAttributes().
						WithPair("k1", []byte("v1")).
						WithPair("k2", []byte("v2")),
				},
				TTL: DefaultTTL,
			}

			records := NewRecords(expected)

			reply := func(req *dns.Msg, truncateTXT bool) *dns.Msg {
				res := &dns.Msg{}
				res.SetReply(req)
				res.Authoritative = true

				q := req.Question[0]
				if truncateTXT && q.Qtype == dns.TypeTXT {
					res.Truncated = true
					return res
				}

				for _, rr := range records {
					h := rr.Header()
					if h.Name == q.Name && h.Rrtype == q.Qtype {
						res.Answer = append(res.Answer, rr)
					}
				}
				return res
			}

			port, stop := startDNSServer(
				func(w dns.ResponseWriter, req *dns.Msg) {
					udpCalls.Add(1)
					_ = w.WriteMsg(reply(req, true))
				},
				func(w dns.ResponseWriter, req *dns.Msg) {
					tcpCalls.Add(1)
					_ = w.WriteMsg(reply(req, false))
				},
			)
			defer stop()

			r := &UnicastResolver{
				Config: &dns.ClientConfig{
					Servers: []string{"127.0.0.1"},
					Port:    port,
				},
			}

			inst, ok, err := r.LookupInstance(ctx, "Instance A", "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(ok).To(BeTrue())
			Expect(inst).To(Equal(expected))
			Expect(udpCalls.Load()).To(Equal(int32(2)))
			Expect(tcpCalls.Load()).To(Equal(int32(1)))
		})

		It("uses the matching TCP network and does not mutate the configured client", func() {
			var (
				udpCalls atomic.Int32
				tcpCalls atomic.Int32
			)

			qname := AbsoluteInstanceEnumerationDomain("_http._tcp", "example.org")
			fullRecord := &dns.PTR{
				Hdr: dns.RR_Header{
					Name:   qname,
					Rrtype: dns.TypePTR,
					Class:  dns.ClassINET,
					Ttl:    120,
				},
				Ptr: AbsoluteServiceInstanceName("Instance A", "_http._tcp", "example.org"),
			}

			port, stop := startDNSServer(
				func(w dns.ResponseWriter, req *dns.Msg) {
					udpCalls.Add(1)
					res := &dns.Msg{}
					res.SetReply(req)
					res.Authoritative = true
					res.Truncated = true
					_ = w.WriteMsg(res)
				},
				func(w dns.ResponseWriter, req *dns.Msg) {
					tcpCalls.Add(1)
					res := &dns.Msg{}
					res.SetReply(req)
					res.Authoritative = true
					res.Answer = []dns.RR{fullRecord}
					_ = w.WriteMsg(res)
				},
			)
			defer stop()

			client := &dns.Client{Net: "udp4"}
			r := &UnicastResolver{
				Client: client,
				Config: &dns.ClientConfig{
					Servers: []string{"127.0.0.1"},
					Port:    port,
				},
			}

			instances, err := r.EnumerateInstances(ctx, "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(instances).To(ConsistOf("Instance A"))
			Expect(udpCalls.Load()).To(Equal(int32(1)))
			Expect(tcpCalls.Load()).To(Equal(int32(1)))
			Expect(client.Net).To(Equal("udp4"))
		})

		It("does not retry when the client is already configured to use TCP", func() {
			var (
				udpCalls atomic.Int32
				tcpCalls atomic.Int32
			)

			qname := AbsoluteInstanceEnumerationDomain("_http._tcp", "example.org")
			record := &dns.PTR{
				Hdr: dns.RR_Header{
					Name:   qname,
					Rrtype: dns.TypePTR,
					Class:  dns.ClassINET,
					Ttl:    120,
				},
				Ptr: AbsoluteServiceInstanceName("Instance A", "_http._tcp", "example.org"),
			}

			port, stop := startDNSServer(
				func(w dns.ResponseWriter, req *dns.Msg) {
					udpCalls.Add(1)
					_ = w.Close()
				},
				func(w dns.ResponseWriter, req *dns.Msg) {
					tcpCalls.Add(1)
					res := &dns.Msg{}
					res.SetReply(req)
					res.Authoritative = true
					res.Truncated = true
					res.Answer = []dns.RR{record}
					_ = w.WriteMsg(res)
				},
			)
			defer stop()

			r := &UnicastResolver{
				Client: &dns.Client{Net: "tcp"},
				Config: &dns.ClientConfig{
					Servers: []string{"127.0.0.1"},
					Port:    port,
				},
			}

			instances, err := r.EnumerateInstances(ctx, "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(instances).To(ConsistOf("Instance A"))
			Expect(udpCalls.Load()).To(Equal(int32(0)))
			Expect(tcpCalls.Load()).To(Equal(int32(1)))
		})

		It("tries the next server instead of returning a truncated response if TCP retry fails", func() {
			var (
				udpCalls atomic.Int32
				tcpCalls atomic.Int32
			)

			qname := AbsoluteInstanceEnumerationDomain("_http._tcp", "example.org")
			partialRecord := &dns.PTR{
				Hdr: dns.RR_Header{
					Name:   qname,
					Rrtype: dns.TypePTR,
					Class:  dns.ClassINET,
					Ttl:    120,
				},
				Ptr: AbsoluteServiceInstanceName("Partial Instance", "_http._tcp", "example.org"),
			}
			fullRecord := &dns.PTR{
				Hdr: dns.RR_Header{
					Name:   qname,
					Rrtype: dns.TypePTR,
					Class:  dns.ClassINET,
					Ttl:    120,
				},
				Ptr: AbsoluteServiceInstanceName("Complete Instance", "_http._tcp", "example.org"),
			}

			port, stop := startDNSServer(
				func(w dns.ResponseWriter, req *dns.Msg) {
					udpCalls.Add(1)
					res := &dns.Msg{}
					res.SetReply(req)
					res.Authoritative = true
					res.Truncated = true
					res.Answer = []dns.RR{partialRecord}
					_ = w.WriteMsg(res)
				},
				func(w dns.ResponseWriter, req *dns.Msg) {
					if tcpCalls.Add(1) == 1 {
						// Fail the first TCP retry to simulate an unreachable/broken TCP endpoint.
						_ = w.Close()
						return
					}

					res := &dns.Msg{}
					res.SetReply(req)
					res.Authoritative = true
					res.Answer = []dns.RR{fullRecord}
					_ = w.WriteMsg(res)
				},
			)
			defer stop()

			r := &UnicastResolver{
				Config: &dns.ClientConfig{
					Servers: []string{"127.0.0.1", "127.0.0.1"},
					Port:    port,
				},
			}

			instances, err := r.EnumerateInstances(ctx, "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(instances).To(ConsistOf("Complete Instance"))
			Expect(udpCalls.Load()).To(Equal(int32(2)))
			Expect(tcpCalls.Load()).To(Equal(int32(2)))
		})

		It("retries over TCP when a truncated UDP packet exceeds the UDP buffer size", func() {
			const instanceCount = 30

			var (
				expected []string
				records  []dns.RR
				udpCalls atomic.Int32
				tcpCalls atomic.Int32
			)

			qname := AbsoluteInstanceEnumerationDomain("_http._tcp", "example.org")

			for i := range instanceCount {
				name := fmt.Sprintf("Oversized Instance %02d", i)
				expected = append(expected, name)
				records = append(records, &dns.PTR{
					Hdr: dns.RR_Header{
						Name:   qname,
						Rrtype: dns.TypePTR,
						Class:  dns.ClassINET,
						Ttl:    120,
					},
					Ptr: AbsoluteServiceInstanceName(name, "_http._tcp", "example.org"),
				})
			}

			port, stop := startDNSServer(
				func(w dns.ResponseWriter, req *dns.Msg) {
					udpCalls.Add(1)
					// Send an oversized UDP response (> 512 bytes) with TC=1 so the
					// client's 512-byte receive buffer cuts it off mid-record (dns.ErrBuf).
					res := &dns.Msg{}
					res.SetReply(req)
					res.Authoritative = true
					res.Truncated = true
					res.Answer = append([]dns.RR(nil), records...)
					_ = w.WriteMsg(res)
				},
				func(w dns.ResponseWriter, req *dns.Msg) {
					tcpCalls.Add(1)
					res := &dns.Msg{}
					res.SetReply(req)
					res.Authoritative = true
					res.Answer = append([]dns.RR(nil), records...)
					_ = w.WriteMsg(res)
				},
			)
			defer stop()

			r := &UnicastResolver{
				Config: &dns.ClientConfig{
					Servers: []string{"127.0.0.1"},
					Port:    port,
				},
			}

			instances, err := r.EnumerateInstances(ctx, "_http._tcp", "example.org")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(instances).To(ConsistOf(expected))
			Expect(udpCalls.Load()).To(Equal(int32(1)))
			Expect(tcpCalls.Load()).To(Equal(int32(1)))
		})
	})
})

// startDNSServer starts UDP and TCP DNS servers bound to the same ephemeral
// port on 127.0.0.1 and returns the port along with a shutdown function.
func startDNSServer(
	udpHandler dns.HandlerFunc,
	tcpHandler dns.HandlerFunc,
) (string, func()) {
	var (
		tcpLn   net.Listener
		udpConn net.PacketConn
		port    string
		err     error
	)

	for range 10 {
		tcpLn, err = net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			continue
		}

		_, port, err = net.SplitHostPort(tcpLn.Addr().String())
		if err != nil {
			_ = tcpLn.Close()
			continue
		}

		udpConn, err = net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			_ = tcpLn.Close()
			continue
		}

		break
	}
	Expect(err).ShouldNot(HaveOccurred())

	start := func(srv *dns.Server) {
		started := make(chan struct{})
		srv.NotifyStartedFunc = func() { close(started) }

		go func() {
			defer GinkgoRecover()
			_ = srv.ActivateAndServe()
		}()

		<-started
	}

	udpServer := &dns.Server{
		PacketConn: udpConn,
		Handler:    udpHandler,
	}
	start(udpServer)

	tcpServer := &dns.Server{
		Listener: tcpLn,
		Handler:  tcpHandler,
	}
	start(tcpServer)

	return port, func() {
		_ = udpServer.Shutdown()
		_ = tcpServer.Shutdown()
	}
}
