#include <iostream>
int main() {
    long long value;
    if (!(std::cin >> value)) return 1;
    std::cout << 2 * value + 1 << std::endl;
}
