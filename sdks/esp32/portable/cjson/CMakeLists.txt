# ESP-SR requires "cjson" and looks up "espressif__cjson" during linking.
# The offline build has no registry name resolution. Forward to the single cJSON library.
idf_component_register(REQUIRES espressif__cjson)
