#include <iostream>

int main() {
    char phase;
    long long value;
    if (!(std::cin >> phase >> value) || phase != 'A') {
        return 1;
    }
    std::cout << value * 2 << std::endl;
}
