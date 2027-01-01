//! Per-worker UDP listener: `recvmmsg` a batch, answer what the fast path can
//! inline, flush those replies with one `sendmmsg`, and spawn a task per miss.
//!
//! A reply leaves from the address the query came to. A socket on the wildcard
//! address would otherwise let the route choose, and on a host with several
//! addresses clients and NAT refuse an answer from another one.

use super::{FastOutcome, MissJob, WorkerCtx, handle_packet, resolve_miss, rewrite};
use crate::authoritative::dispatch::{SlowJob, run_slow};
use crate::edns::Transport;
use crate::runtime::Runtime;
use socket2::{Domain, Protocol, SockAddr, Socket, Type};
use std::io;
use std::mem::size_of;
use std::net::{Ipv4Addr, Ipv6Addr, SocketAddr, SocketAddrV4, SocketAddrV6, UdpSocket};
use std::os::fd::AsRawFd;
use std::rc::Rc;
use std::sync::Arc;
use tokio::io::unix::AsyncFd;

pub const BATCH: usize = 64;
const RECV_SIZE: usize = 4096;
/// Replies from the fast path never exceed the UDP cap of 1232 bytes.
const SEND_SIZE: usize = 1232;
const SOCKET_BUFFER: usize = 4 << 20;

pub fn bind_udp(addr: SocketAddr) -> io::Result<UdpSocket> {
    let s = Socket::new(Domain::for_address(addr), Type::DGRAM, Some(Protocol::UDP))?;
    s.set_reuse_port(true)?;
    if addr.is_ipv6() {
        s.set_only_v6(true)?;
    }
    // The kernel clamps these to net.core.[rw]mem_max.
    s.set_recv_buffer_size(SOCKET_BUFFER)?;
    s.set_send_buffer_size(SOCKET_BUFFER)?;
    s.set_nonblocking(true)?;
    if addr.ip().is_unspecified() {
        let (level, option) = match addr {
            SocketAddr::V4(_) => (libc::IPPROTO_IP, libc::IP_PKTINFO),
            SocketAddr::V6(_) => (libc::IPPROTO_IPV6, libc::IPV6_RECVPKTINFO),
        };
        let on: libc::c_int = 1;
        // SAFETY: the value is a live int of the length given.
        let r = unsafe {
            libc::setsockopt(
                s.as_raw_fd(),
                level,
                option,
                (&raw const on).cast(),
                size_of::<libc::c_int>() as libc::socklen_t,
            )
        };
        if r < 0 {
            return Err(io::Error::last_os_error());
        }
    }
    s.bind(&addr.into())?;
    Ok(s.into())
}

/// The address of this host a query came to. `Any` leaves the choice to the
/// route: the socket is bound to one address, or the query was a multicast.
#[derive(Clone, Copy, Debug, PartialEq)]
enum Local {
    Any,
    V4(Ipv4Addr),
    V6(Ipv6Addr),
}

/// Room for one `in_pktinfo` or `in6_pktinfo` with its header.
#[repr(C, align(8))]
#[derive(Clone, Copy)]
struct Control([u8; 64]);

const _: () = assert!(
    // SAFETY: CMSG_SPACE only computes a length.
    unsafe { libc::CMSG_SPACE(size_of::<libc::in6_pktinfo>() as u32) } as usize
        <= size_of::<Control>()
);

/// Reads the address out of the control messages of a received datagram.
fn local_of(msg: &libc::msghdr) -> Local {
    // SAFETY: `msg` came back from a receive call with its control buffer still
    // live, so the CMSG macros stay inside what the kernel wrote there.
    unsafe {
        let mut c = libc::CMSG_FIRSTHDR(msg);
        while !c.is_null() {
            match ((*c).cmsg_level, (*c).cmsg_type) {
                (libc::IPPROTO_IP, libc::IP_PKTINFO) => {
                    let i: libc::in_pktinfo = libc::CMSG_DATA(c)
                        .cast::<libc::in_pktinfo>()
                        .read_unaligned();
                    return Local::V4(Ipv4Addr::from(u32::from_be(i.ipi_spec_dst.s_addr)));
                }
                (libc::IPPROTO_IPV6, libc::IPV6_PKTINFO) => {
                    let i: libc::in6_pktinfo = libc::CMSG_DATA(c)
                        .cast::<libc::in6_pktinfo>()
                        .read_unaligned();
                    let a = Ipv6Addr::from(i.ipi6_addr.s6_addr);
                    return if a.is_multicast() {
                        Local::Any
                    } else {
                        Local::V6(a)
                    };
                }
                _ => c = libc::CMSG_NXTHDR(msg, c),
            }
        }
    }
    Local::Any
}

impl Control {
    /// Writes the control message that sends from `local` and returns its length.
    fn send_from(&mut self, local: Local) -> usize {
        fn put<T>(to: &mut Control, level: libc::c_int, kind: libc::c_int, info: T) -> usize {
            let len = size_of::<T>() as u32;
            // SAFETY: the buffer is aligned for a cmsghdr, and the assertion
            // above says that header and value fit.
            unsafe {
                let c = to.0.as_mut_ptr().cast::<libc::cmsghdr>();
                (*c).cmsg_level = level;
                (*c).cmsg_type = kind;
                (*c).cmsg_len = libc::CMSG_LEN(len) as _;
                libc::CMSG_DATA(c).cast::<T>().write_unaligned(info);
                libc::CMSG_SPACE(len) as usize
            }
        }
        // Interface 0: the route still decides where the reply leaves.
        match local {
            Local::Any => 0,
            Local::V4(a) => put(
                self,
                libc::IPPROTO_IP,
                libc::IP_PKTINFO,
                libc::in_pktinfo {
                    ipi_ifindex: 0,
                    ipi_spec_dst: libc::in_addr {
                        s_addr: u32::from(a).to_be(),
                    },
                    ipi_addr: libc::in_addr { s_addr: 0 },
                },
            ),
            Local::V6(a) => put(
                self,
                libc::IPPROTO_IPV6,
                libc::IPV6_PKTINFO,
                libc::in6_pktinfo {
                    ipi6_addr: libc::in6_addr {
                        s6_addr: a.octets(),
                    },
                    ipi6_ifindex: 0,
                },
            ),
        }
    }
}

/// `BATCH` all-zero C structs.
fn zeroed_array<T>() -> Box<[T]> {
    // SAFETY: only instantiated with plain libc structs, for which all-zero
    // bytes (null pointers, zero lengths) are valid values.
    (0..BATCH).map(|_| unsafe { std::mem::zeroed() }).collect()
}

/// Preallocated datagram buffers with their `mmsghdr`/`iovec`/address arrays.
struct Batch {
    size: usize,
    bufs: Box<[u8]>,
    names: Box<[libc::sockaddr_storage]>,
    iovs: Box<[libc::iovec]>,
    controls: Box<[Control]>,
    /// Lengths of `controls` for sending.
    control_lens: [usize; BATCH],
    msgs: Box<[libc::mmsghdr]>,
}

impl Batch {
    fn new(size: usize) -> Batch {
        Batch {
            size,
            bufs: vec![0u8; BATCH * size].into_boxed_slice(),
            names: zeroed_array(),
            iovs: zeroed_array(),
            controls: vec![Control([0; 64]); BATCH].into_boxed_slice(),
            control_lens: [0; BATCH],
            msgs: zeroed_array(),
        }
    }

    fn buf(&self, i: usize) -> &[u8] {
        &self.bufs[i * self.size..(i + 1) * self.size]
    }

    fn buf_mut(&mut self, i: usize) -> &mut [u8] {
        &mut self.bufs[i * self.size..(i + 1) * self.size]
    }

    /// Points the first `count` headers at their buffers and addresses. Called
    /// right before each syscall so no Rust reference outlives the pointers.
    fn wire_up(&mut self, count: usize, receive: bool) {
        let bufs = self.bufs.as_mut_ptr();
        let names = self.names.as_mut_ptr();
        let iovs = self.iovs.as_mut_ptr();
        let controls = self.controls.as_mut_ptr();
        for i in 0..count {
            let msg = &mut self.msgs[i];
            // SAFETY: i < BATCH, the length of every array.
            unsafe {
                (*iovs.add(i)).iov_base = bufs.add(i * self.size).cast();
                if receive {
                    (*iovs.add(i)).iov_len = self.size;
                }
                msg.msg_hdr.msg_name = names.add(i).cast();
                msg.msg_hdr.msg_iov = iovs.add(i);
                msg.msg_hdr.msg_control = controls.add(i).cast();
            }
            msg.msg_hdr.msg_iovlen = 1;
            msg.msg_hdr.msg_controllen = if receive {
                size_of::<Control>()
            } else {
                self.control_lens[i]
            } as _;
            msg.msg_hdr.msg_flags = 0;
            if receive {
                msg.msg_hdr.msg_namelen = size_of::<libc::sockaddr_storage>() as libc::socklen_t;
                msg.msg_len = 0;
            }
        }
    }
}

pub async fn run_udp(ctx: Rc<WorkerCtx>, sock: UdpSocket) {
    let fd = match AsyncFd::new(sock) {
        Ok(fd) => Rc::new(fd),
        Err(e) => {
            eprintln!("nexora-engine: udp listener: {e}");
            return;
        }
    };
    let mut rx = Batch::new(RECV_SIZE);
    let mut tx = Batch::new(SEND_SIZE);
    loop {
        let received = recv_batch(&fd, &mut rx).await;
        let mut queued = 0;
        for i in 0..received {
            let Some(client) = to_socket_addr(&rx.names[i]) else {
                continue;
            };
            let local = local_of(&rx.msgs[i].msg_hdr);
            let len = rx.msgs[i].msg_len as usize;
            let rt = ctx.shared.runtime.load();
            let outcome = handle_packet(
                &ctx,
                &rt,
                &rx.buf(i)[..len],
                client,
                Transport::Udp,
                tx.buf_mut(queued),
            );
            match outcome {
                FastOutcome::Reply(n) => {
                    tx.names[queued] = rx.names[i];
                    tx.msgs[queued].msg_hdr.msg_namelen = rx.msgs[i].msg_hdr.msg_namelen;
                    tx.iovs[queued].iov_len = n;
                    tx.control_lens[queued] = tx.controls[queued].send_from(local);
                    queued += 1;
                }
                FastOutcome::Drop => {}
                FastOutcome::Miss(job) => {
                    let rt = ctx.shared.runtime.load_full();
                    tokio::task::spawn_local(answer_miss(ctx.clone(), fd.clone(), rt, job, local));
                }
                FastOutcome::Rewrite(job) => {
                    let rt = ctx.shared.runtime.load_full();
                    tokio::task::spawn_local(answer_rewrite(
                        ctx.clone(),
                        fd.clone(),
                        rt,
                        job,
                        local,
                    ));
                }
                FastOutcome::Slow(job) => {
                    let rt = ctx.shared.runtime.load_full();
                    tokio::task::spawn_local(answer_slow(ctx.clone(), fd.clone(), rt, job, local));
                }
            }
        }
        if queued > 0 {
            send_batch(&fd, &mut tx, queued).await;
        }
    }
}

/// Waits for readiness and receives up to `BATCH` datagrams.
async fn recv_batch(fd: &AsyncFd<UdpSocket>, rx: &mut Batch) -> usize {
    loop {
        let Ok(mut guard) = fd.readable().await else {
            continue;
        };
        rx.wire_up(BATCH, true);
        let result = guard.try_io(|inner| {
            // SAFETY: `wire_up` pointed every header at live buffers of `rx`.
            let n = unsafe {
                libc::recvmmsg(
                    inner.as_raw_fd(),
                    rx.msgs.as_mut_ptr(),
                    BATCH as _,
                    libc::MSG_DONTWAIT,
                    std::ptr::null_mut(),
                )
            };
            if n < 0 {
                Err(io::Error::last_os_error())
            } else {
                Ok(n as usize)
            }
        });
        match result {
            Ok(Ok(n)) if n > 0 => return n,
            // Transient errors (EINTR, ENOMEM) and would-block: wait again.
            _ => {}
        }
    }
}

/// Sends the first `count` queued replies, waiting on `EAGAIN` and dropping a
/// datagram the kernel refuses outright.
async fn send_batch(fd: &AsyncFd<UdpSocket>, tx: &mut Batch, count: usize) {
    tx.wire_up(count, false);
    let mut sent = 0;
    while sent < count {
        let Ok(mut guard) = fd.writable().await else {
            return;
        };
        let result = guard.try_io(|inner| {
            // SAFETY: `wire_up` pointed headers 0..count at live buffers of `tx`.
            let n = unsafe {
                libc::sendmmsg(
                    inner.as_raw_fd(),
                    tx.msgs.as_mut_ptr().add(sent),
                    (count - sent) as _,
                    0,
                )
            };
            if n < 0 {
                Err(io::Error::last_os_error())
            } else {
                Ok(n as usize)
            }
        });
        match result {
            Ok(Ok(n)) => sent += n.max(1),
            Ok(Err(e)) if e.kind() == io::ErrorKind::Interrupted => {}
            Ok(Err(_)) => sent += 1,
            Err(_would_block) => {}
        }
    }
}

async fn answer_miss(
    ctx: Rc<WorkerCtx>,
    fd: Rc<AsyncFd<UdpSocket>>,
    rt: Arc<Runtime>,
    job: MissJob,
    local: Local,
) {
    let client = job.client;
    let reply = resolve_miss(ctx, rt, job).await;
    send_reply(&fd, &reply, client, local).await;
}

async fn answer_rewrite(
    ctx: Rc<WorkerCtx>,
    fd: Rc<AsyncFd<UdpSocket>>,
    rt: Arc<Runtime>,
    job: rewrite::RewriteJob,
    local: Local,
) {
    let client = job.client;
    let reply = rewrite::run_rewrite_job(ctx, rt, job).await;
    send_reply(&fd, &reply, client, local).await;
}

/// UDP carries one message: the first of the slow job's reply.
async fn answer_slow(
    ctx: Rc<WorkerCtx>,
    fd: Rc<AsyncFd<UdpSocket>>,
    rt: Arc<Runtime>,
    job: SlowJob,
    local: Local,
) {
    let client = job.client;
    let msgs = run_slow(ctx, rt, job).await;
    if let Some(first) = msgs.first() {
        send_reply(&fd, first, client, local).await;
    }
}

/// Sends one reply built off the fast path; an empty reply sends nothing.
async fn send_reply(fd: &AsyncFd<UdpSocket>, reply: &[u8], client: SocketAddr, local: Local) {
    if reply.is_empty() {
        return;
    }
    loop {
        let Ok(mut guard) = fd.writable().await else {
            return;
        };
        // Any error other than would-block drops the reply.
        if guard
            .try_io(|inner| send_from(inner.get_ref(), reply, client, local))
            .is_ok()
        {
            return;
        }
    }
}

/// `sendto` with a source address.
fn send_from(sock: &UdpSocket, reply: &[u8], client: SocketAddr, local: Local) -> io::Result<()> {
    let to = SockAddr::from(client);
    let mut control = Control([0; 64]);
    let control_len = control.send_from(local);
    let mut iov = libc::iovec {
        iov_base: reply.as_ptr().cast_mut().cast(),
        iov_len: reply.len(),
    };
    // SAFETY: a msghdr is a plain struct for which zeros are valid, all its
    // pointers are to values that live until the call is over, and sending
    // writes through none of them.
    let sent = unsafe {
        let mut msg: libc::msghdr = std::mem::zeroed();
        msg.msg_name = to.as_ptr().cast_mut().cast();
        msg.msg_namelen = to.len();
        msg.msg_iov = &raw mut iov;
        msg.msg_iovlen = 1;
        msg.msg_control = (&raw mut control).cast();
        msg.msg_controllen = control_len as _;
        libc::sendmsg(sock.as_raw_fd(), &raw const msg, 0)
    };
    if sent < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

fn to_socket_addr(s: &libc::sockaddr_storage) -> Option<SocketAddr> {
    match i32::from(s.ss_family) {
        libc::AF_INET => {
            // SAFETY: the family says the storage holds a sockaddr_in.
            let a = unsafe { &*(s as *const libc::sockaddr_storage).cast::<libc::sockaddr_in>() };
            Some(SocketAddr::V4(SocketAddrV4::new(
                Ipv4Addr::from(u32::from_be(a.sin_addr.s_addr)),
                u16::from_be(a.sin_port),
            )))
        }
        libc::AF_INET6 => {
            // SAFETY: the family says the storage holds a sockaddr_in6.
            let a = unsafe { &*(s as *const libc::sockaddr_storage).cast::<libc::sockaddr_in6>() };
            Some(SocketAddr::V6(SocketAddrV6::new(
                Ipv6Addr::from(a.sin6_addr.s6_addr),
                u16::from_be(a.sin6_port),
                a.sin6_flowinfo,
                a.sin6_scope_id,
            )))
        }
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Receives one query as `run_udp` does and answers it both ways.
    async fn round(listen: &str, ask: &str) {
        let fd = AsyncFd::new(bind_udp(listen.parse().unwrap()).unwrap()).unwrap();
        let port = fd.get_ref().local_addr().unwrap().port();
        let target: SocketAddr = (ask.parse::<std::net::IpAddr>().unwrap(), port).into();
        let home = if target.is_ipv4() {
            "127.0.0.1:0"
        } else {
            "[::1]:0"
        };
        let client = UdpSocket::bind(home).unwrap();
        client.set_nonblocking(true).unwrap();
        let client = tokio::net::UdpSocket::from_std(client).unwrap();
        client.send_to(b"query", target).await.unwrap();

        let mut rx = Batch::new(RECV_SIZE);
        assert_eq!(recv_batch(&fd, &mut rx).await, 1);
        let local = local_of(&rx.msgs[0].msg_hdr);
        let from = to_socket_addr(&rx.names[0]).unwrap();

        send_reply(&fd, b"slow", from, local).await;
        let mut tx = Batch::new(SEND_SIZE);
        tx.buf_mut(0)[..4].copy_from_slice(b"fast");
        tx.names[0] = rx.names[0];
        tx.msgs[0].msg_hdr.msg_namelen = rx.msgs[0].msg_hdr.msg_namelen;
        tx.iovs[0].iov_len = 4;
        tx.control_lens[0] = tx.controls[0].send_from(local);
        send_batch(&fd, &mut tx, 1).await;

        for want in [b"slow", b"fast"] {
            let mut buf = [0; 16];
            let (n, source) = tokio::time::timeout(
                std::time::Duration::from_secs(5),
                client.recv_from(&mut buf),
            )
            .await
            .unwrap()
            .unwrap();
            assert_eq!((&buf[..n], source), (&want[..], target));
        }
    }

    #[tokio::test]
    async fn replies_come_from_the_address_that_was_asked() {
        // The route to the client alone would choose 127.0.0.1.
        round("0.0.0.0:0", "127.0.0.2").await;
        round("0.0.0.0:0", "127.0.0.1").await;
        round("127.0.0.3:0", "127.0.0.3").await;
        if UdpSocket::bind("[::1]:0").is_ok() {
            round("[::]:0", "::1").await;
        }
    }
}
