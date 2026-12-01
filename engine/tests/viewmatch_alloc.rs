//! `ViewMatcher::select` performs no heap allocation, for IPv4, IPv6 and mapped clients.

use nexora_engine::authoritative::viewmatch::{ViewMatcher, v4_net, v6_net};
use std::alloc::{GlobalAlloc, Layout, System};
use std::cell::Cell;
use std::net::IpAddr;

// Only allocations made by a thread that armed itself count, on that thread.
struct Counting;
thread_local! {
    static ARMED: Cell<bool> = const { Cell::new(false) };
    static ALLOCS: Cell<u64> = const { Cell::new(0) };
}
fn record() {
    if ARMED.try_with(Cell::get).unwrap_or(false) {
        let _ = ALLOCS.try_with(|c| c.set(c.get() + 1));
    }
}
unsafe impl GlobalAlloc for Counting {
    unsafe fn alloc(&self, l: Layout) -> *mut u8 {
        record();
        unsafe { System.alloc(l) }
    }
    unsafe fn dealloc(&self, p: *mut u8, l: Layout) {
        unsafe { System.dealloc(p, l) }
    }
    unsafe fn realloc(&self, p: *mut u8, l: Layout, n: usize) -> *mut u8 {
        record();
        unsafe { System.realloc(p, l, n) }
    }
}
#[global_allocator]
static GLOBAL: Counting = Counting;

#[test]
fn select_does_not_allocate() {
    let views: Vec<_> = (0..31u32)
        .map(|i| {
            vec![
                v4_net((10 << 24) | (i << 16), 16),
                v4_net((10 << 24) | (i << 16) | 0x0100, 24),
                v6_net((0x2001_0db8u128 << 96) | (u128::from(i) << 80), 48),
            ]
        })
        .collect();
    let m = ViewMatcher::build(&views).unwrap();
    let clients: Vec<IpAddr> = vec![
        "10.3.1.9".parse().unwrap(),
        "10.30.2.2".parse().unwrap(),
        "192.0.2.1".parse().unwrap(),
        "2001:db8:5::1".parse().unwrap(),
        "fe80::1".parse().unwrap(),
        "::ffff:10.3.1.9".parse().unwrap(),
    ];
    let mut sum = 0u64;
    ARMED.with(|a| a.set(true));
    for _ in 0..10_000 {
        for &c in &clients {
            sum += u64::from(m.select(std::hint::black_box(c)));
        }
    }
    ARMED.with(|a| a.set(false));
    assert!(sum > 0);
    assert_eq!(ALLOCS.with(Cell::get), 0, "select allocated");
}
