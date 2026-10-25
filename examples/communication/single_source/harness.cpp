#include <iostream>
long long encode(long long value);
long long decode(long long value);
int main() {
    long long value;
    if (!(std::cin >> value)) return 1;
    std::cout << decode(encode(value)) << std::endl;
}
