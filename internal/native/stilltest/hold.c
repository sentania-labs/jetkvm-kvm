#include <stdatomic.h>
#include <unistd.h>

// A test holds the capture thread between the sampling and the hand-over.
static atomic_int hold = 0;
static atomic_int held = 0;

void still_test_after_sample(void)
{
    while (atomic_load(&hold))
    {
        atomic_store(&held, 1);
        usleep(1000);
    }
    atomic_store(&held, 0);
}

void still_test_set_hold(int value) { atomic_store(&hold, value); }
int still_test_is_held(void) { return atomic_load(&held); }
