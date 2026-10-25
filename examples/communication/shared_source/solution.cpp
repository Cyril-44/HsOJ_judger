#include <iostream>

// Compiled once, started in a fresh process for each phase.
int main() {
    char phase;
    long long value;
    if (!(std::cin >> phase >> value)) {
        return 1;
    }
    if (phase == 'A') {
        std::cout << value * 2 << std::endl;
    } else if (phase == 'B') {
        std::cout << value + 1 << std::endl;
    } else {
        return 1;
    }
}
