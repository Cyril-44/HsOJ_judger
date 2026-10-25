#include <iostream>

int main() {
    char phase;
    long long value;
    if (!(std::cin >> phase >> value) || phase != 'B') {
        return 1;
    }
    std::cout << value + 1 << std::endl;
}
