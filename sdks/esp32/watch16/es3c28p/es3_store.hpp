#pragma once
#include "provision.hpp"

namespace watch {
enum class Stored { Empty, Present, Failed };
class StationStore {
public:
    bool mount();
    Stored load(Station& out) const;
    bool save(const Station& current) const;
    bool forget() const;
private:
    bool mounted_=false;
};
} // namespace watch
