# The ID is the volume key. For file-based pools this is the path of the file;
# "virsh vol-key --pool default example.qcow2" prints it.
terraform import libvirt_volume.example /var/lib/libvirt/images/example.qcow2
