add_library(photon_wire STATIC
    src/canp.cpp
    src/protocol_v2.cpp
    src/control_v2.cpp
)
target_include_directories(photon_wire PUBLIC ${CMAKE_CURRENT_SOURCE_DIR}/include)
target_link_libraries(photon_wire PUBLIC photon_base)
photon_apply_warnings(photon_wire)
