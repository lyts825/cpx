#pragma once

#include <cpx/task.h>
#include <cpx/result.hpp>
#include <algorithm>
#include <array>
#include <atomic>
#include <exception>
#include <functional>
#include <memory>
#include <type_traits>
#include <vector>
#ifndef __wasi__
#include <condition_variable>
#include <mutex>
#include <thread>
#endif

namespace cpx::task {
namespace detail {

struct failure {
#ifdef __cpp_exceptions
    std::exception_ptr error;
    template<class F> void call(F&& f) noexcept {
        try { f(); } catch (...) { error = std::current_exception(); }
    }
    void check() const { if (error) std::rethrow_exception(error); }
#else
    template<class F> void call(F&& f) noexcept { f(); }
    void check() const noexcept {}
#endif
};

// A bounded team shares the loop with the caller. WASI workers are returned
// to the VM at the end of each loop so other libraries can use the quota.
inline constexpr size_t max_workers = 7;
#ifndef __wasi__
class pool {
    std::array<cpx_task, max_workers> workers_{};
    size_t count_ = 0, pending_ = 0, generation_ = 0;
    std::mutex admission_, lock_;
    std::condition_variable ready_, done_;
    cpx_task_fn run_ = nullptr;
    void* arg_ = nullptr;
    bool stopping_ = false;

    static void worker(void* arg) {
        auto& p = *static_cast<pool*>(arg);
        size_t previous = 0;
        std::unique_lock<std::mutex> lock(p.lock_);
        for (;;) {
            p.ready_.wait(lock, [&] { return p.stopping_ || previous != p.generation_; });
            if (p.stopping_) return;
            previous = p.generation_;
            lock.unlock();
            p.run_(p.arg_);
            lock.lock();
            if (--p.pending_ == 0) p.done_.notify_one();
        }
    }
public:
    ~pool() {
        {
            std::lock_guard<std::mutex> lock(lock_);
            stopping_ = true;
        }
        ready_.notify_all();
        for (size_t i = 0; i < count_; ++i) cpx_task_join(&workers_[i]);
    }

    void run(size_t n, cpx_task_fn fn, void* arg) {
        // Another loop or a nested call must not wait for its own workers.
        static thread_local bool participating = false;
        if (participating) return fn(arg);
        std::unique_lock<std::mutex> admission(admission_, std::try_to_lock);
        if (!admission) return fn(arg);
        const size_t limit = std::min<size_t>(max_workers, std::max(1u, std::thread::hardware_concurrency()) - 1);
        {
            std::lock_guard<std::mutex> lock(lock_);
            while (count_ < limit && count_ < n - 1) {
                if (cpx_task_try_start(&workers_[count_], worker, this)) break;
                ++count_;
            }
            pending_ = count_;
            run_ = fn;
            arg_ = arg;
            ++generation_;
        }
        ready_.notify_all();
        participating = true;
        fn(arg);
        participating = false;
        std::unique_lock<std::mutex> lock(lock_);
        done_.wait(lock, [&] { return pending_ == 0; });
    }
};

inline pool& native_pool() {
    static pool workers;
    return workers;
}
#endif

template<class F>
void team(size_t count, F& fn) {
    auto call = [](void* p) { (*static_cast<F*>(p))(); };
#if !defined(__wasi__)
    native_pool().run(count, call, &fn);
#elif defined(__wasm_atomics__)
    std::array<cpx_task, max_workers> workers{};
    size_t started = 0;
    while (started < workers.size() && started < count - 1) {
        if (cpx_task_try_start(&workers[started], call, &fn)) break;
        ++started;
    }
    fn();
    for (size_t i = 0; i < started; ++i) cpx_task_join(&workers[i]);
#else
    (void)count;
    (void)call;
    fn();
#endif
}

struct state {
    cpx_task worker{};
    failure failed;
    virtual ~state() = default;
    virtual void execute() = 0;
    static void run(void* p) {
        auto& s = *static_cast<state*>(p);
        s.failed.call([&] { s.execute(); });
    }
};

template<class F>
struct operation final : state {
    F callback;
    explicit operation(F f) : callback(std::move(f)) {}
    void execute() override { callback(); }
};

} // namespace detail

class job {
    std::unique_ptr<detail::state> state_;
public:
    explicit job(std::unique_ptr<detail::state> state) : state_(std::move(state)) {}
    job(job&&) noexcept = default;
    ~job() { if (state_) cpx_task_join(&state_->worker); }
    void wait() {
        if (state_) {
            cpx_task_join(&state_->worker);
            state_->failed.check();
        }
    }
};

template<class F>
result<job> try_submit(F&& callback) {
    std::unique_ptr<detail::state> s =
        std::make_unique<detail::operation<std::decay_t<F>>>(std::forward<F>(callback));
    int rc = cpx_task_try_start(&s->worker, detail::state::run, s.get());
    if (rc) return {errc::no_worker, rc};
    return job(std::move(s));
}

template<class F>
job submit(F&& callback) {
    std::unique_ptr<detail::state> s =
        std::make_unique<detail::operation<std::decay_t<F>>>(std::forward<F>(callback));
    cpx_task_start(&s->worker, detail::state::run, s.get());
    return job(std::move(s));
}

template<class A, class B, class F>
void parallel_for(A first, B last, F&& fn) {
    using I = std::common_type_t<A, B>;
    static_assert(std::is_integral_v<I> && !std::is_same_v<I, bool>);
    const I begin = first, end = last;
    if (end <= begin) return;
#if defined(__wasi__) && !defined(__wasm_atomics__)
    for (I i = begin; i != end; ++i) fn(i);
#else
    using U = std::make_unsigned_t<I>;
    const U count = static_cast<U>(end) - static_cast<U>(begin);
    if (count == 1) { fn(begin); return; }
    std::atomic<I> next{begin};
#ifdef __cpp_exceptions
    std::atomic_flag stopped = ATOMIC_FLAG_INIT;
#endif
    detail::failure failed;
    auto work = [&] {
        I i = next.load(std::memory_order_relaxed);
        while (i < end) {
            if (!next.compare_exchange_weak(i, static_cast<I>(i + 1), std::memory_order_relaxed))
                continue;
#ifdef __cpp_exceptions
            try {
#endif
                fn(i);
#ifdef __cpp_exceptions
            } catch (...) {
                if (!stopped.test_and_set()) {
                    failed.error = std::current_exception();
                    next.store(end);
                }
                return;
            }
#endif
            ++i;
        }
    };
    detail::team(std::min<U>(count, detail::max_workers + 1), work);
    failed.check();
#endif
}

template<class... F>
void invoke(F&&... functions) {
    std::array<std::function<void()>, sizeof...(F)> calls{std::ref(functions)...};
    parallel_for(size_t(0), calls.size(), [&](size_t i) { calls[i](); });
}

template<class Range, class F>
auto map(const Range& data, F&& fn) {
    using T = std::decay_t<decltype(fn(data[0]))>;
    std::vector<std::optional<T>> slots(data.size());
    parallel_for(size_t(0), slots.size(), [&](size_t i) { slots[i].emplace(fn(data[i])); });
    std::vector<T> values;
    values.reserve(slots.size());
    for (auto& item : slots) values.push_back(std::move(*item));
    return values;
}

} // namespace cpx::task
