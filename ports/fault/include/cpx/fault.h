#ifndef CPX_FAULT_H
#define CPX_FAULT_H

#include <stdint.h>

/* ABI 1. Pass by pointer at C and DLL boundaries. Domain zero with all
   other fields zero means success. Domain IDs are assigned by the API owner. */
typedef struct cpx_fault_status_v1 {
    int64_t code;
    uint32_t domain;
    int32_t native;
} cpx_fault_status_v1;

typedef cpx_fault_status_v1 cpx_fault_status;

static inline cpx_fault_status cpx_fault_ok(void) {
    const cpx_fault_status value = {0, 0, 0};
    return value;
}

static inline int cpx_fault_is_ok(cpx_fault_status status) {
    return status.domain == 0 && status.code == 0 && status.native == 0;
}

#endif
