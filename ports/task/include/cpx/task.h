#pragma once

#include <errno.h>
#ifdef _WIN32
#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>
#include <process.h>
#elif !defined(__wasi__) || defined(__wasm_atomics__)
#include <pthread.h>
#endif

typedef void (*cpx_task_fn)(void *);

// Keep the descriptor and argument alive and stationary through join.
typedef struct cpx_task {
    cpx_task_fn fn;
    void *arg;
    int running;
#ifdef _WIN32
    HANDLE handle;
#elif !defined(__wasi__) || defined(__wasm_atomics__)
    pthread_t handle;
#endif
} cpx_task;

#ifdef _WIN32
static inline unsigned __stdcall cpx_task_entry(void *p) {
#else
static inline void *cpx_task_entry(void *p) {
#endif
    cpx_task *t = (cpx_task *)p;
    t->fn(t->arg);
    return 0;
}

// Return an error without calling fn if no worker could be created.
static inline int cpx_task_try_start(cpx_task *t, cpx_task_fn fn, void *arg) {
    t->fn = fn;
    t->arg = arg;
    t->running = 0;
#ifdef _WIN32
    t->handle = (HANDLE)_beginthreadex(NULL, 0, cpx_task_entry, t, 0, NULL);
    if (!t->handle) return EAGAIN;
#elif !defined(__wasi__) || defined(__wasm_atomics__)
    int rc = pthread_create(&t->handle, NULL, cpx_task_entry, t);
    if (rc) return rc;
#else
    return EAGAIN;
#endif
    t->running = 1;
    return 0;
}

static inline void cpx_task_start(cpx_task *t, cpx_task_fn fn, void *arg) {
    if (cpx_task_try_start(t, fn, arg)) fn(arg);
}

static inline void cpx_task_join(cpx_task *t) {
    if (!t->running) return;
#ifdef _WIN32
    WaitForSingleObject(t->handle, INFINITE);
    CloseHandle(t->handle);
#elif !defined(__wasi__) || defined(__wasm_atomics__)
    pthread_join(t->handle, NULL);
#endif
    t->running = 0;
}
